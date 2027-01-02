package activityrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// ActivityDirectLimitTransitionContext returns the current completed or active
// direct-counterpart classification policy.
func (r *Repository) ActivityDirectLimitTransitionContext(
	ctx context.Context,
) (activityrecord.DirectLimitTransition, error) {
	return activityrecord.ReadDirectLimitTransition(ctx, r.db)
}

// ClaimActivityDirectLimitTransitionContext serializes a policy change behind
// the identity mutation lock. An active transition is returned for crash help.
func (r *Repository) ClaimActivityDirectLimitTransitionContext(
	ctx context.Context,
	target int,
) (activityrecord.DirectLimitTransition, error) {
	if target <= 0 {
		return activityrecord.DirectLimitTransition{},
			fmt.Errorf("%w: max direct counterparts must be positive", activityrecord.ErrInvalid)
	}
	var result activityrecord.DirectLimitTransition
	err := r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		current, err := activityrecord.ReadDirectLimitTransition(ctx, tx)
		if err != nil {
			return err
		}
		if current.Active ||
			(current.Target == target && current.Generation > 0) {
			result = current
			return nil
		}
		current.Active = true
		current.Target = target
		current.Generation++
		if err := dbcore.SetMetadataValue(ctx, tx,
			activityrecord.DirectLimitActiveKey, strconv.Itoa(target)); err != nil {
			return err
		}
		if err := dbcore.SetMetadataValue(ctx, tx,
			activityrecord.DirectLimitGenerationKey,
			strconv.FormatInt(current.Generation, 10)); err != nil {
			return err
		}
		result = current
		return nil
	})
	return result, err
}

// CompleteActivityDirectLimitTransitionContext commits a fully replayed policy
// only when the exact generation remains active and the queue is drained.
func (r *Repository) CompleteActivityDirectLimitTransitionContext(
	ctx context.Context,
	observed activityrecord.DirectLimitTransition,
) error {
	if !observed.Active || observed.Generation <= 0 || observed.Target <= 0 {
		return fmt.Errorf("%w: active direct-counterpart transition is required",
			activityrecord.ErrInvalid)
	}
	return r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		current, err := activityrecord.ReadDirectLimitTransition(ctx, tx)
		if err != nil {
			return err
		}
		if current != observed {
			return &ErrProjectionStale{
				Reason: "direct-counterpart transition changed",
			}
		}
		var pending int64
		if err := tx.QueryRowContext(ctx, projectionPendingQuery).Scan(&pending); err != nil {
			return fmt.Errorf("check pending activity queue: %w", err)
		}
		if pending != 0 {
			return &ErrProjectionStale{
				Reason: "activity queue changed during direct-counterpart transition",
			}
		}
		if err := dbcore.SetMetadataValue(ctx, tx,
			activityrecord.DirectLimitKey, strconv.Itoa(observed.Target)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM archive_metadata WHERE key = ?`,
			activityrecord.DirectLimitActiveKey); err != nil {
			return fmt.Errorf("clear active direct-counterpart limit: %w", err)
		}
		return nil
	})
}

func (r *Repository) ActivityTimezoneTransitionContext(
	ctx context.Context,
) (activityrecord.TimezoneTransition, error) {
	return activityrecord.ReadTimezoneTransition(ctx, r.db)
}

// ClaimActivityTimezoneTransitionContext serializes transition claims behind
// the identity mutation lock. An already-active transition is returned so a
// differently configured worker can yield or help the persisted target.
func (r *Repository) ClaimActivityTimezoneTransitionContext(
	ctx context.Context,
	target string,
) (activityrecord.TimezoneTransition, error) {
	if strings.TrimSpace(target) == "" {
		return activityrecord.TimezoneTransition{},
			fmt.Errorf("%w: timezone is required", activityrecord.ErrInvalid)
	}
	// Replay keys on the persisted zone NAME. "Local" resolves against the
	// host's TZ setting, so a host change would skew new projections without
	// ever triggering a replay of existing rows.
	if target == "Local" {
		return activityrecord.TimezoneTransition{},
			fmt.Errorf("%w: timezone %q is host-dependent; use UTC or an IANA zone name",
				activityrecord.ErrInvalid, target)
	}
	if _, err := time.LoadLocation(target); err != nil {
		return activityrecord.TimezoneTransition{},
			fmt.Errorf("%w: invalid timezone %q: %w", activityrecord.ErrInvalid, target, err)
	}
	var result activityrecord.TimezoneTransition
	err := r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		current, err := activityrecord.ReadTimezoneTransition(ctx, tx)
		if err != nil {
			return err
		}
		if current.Active ||
			(current.Target == target && current.Generation > 0) {
			result = current
			return nil
		}
		current.Active = true
		current.Target = target
		current.Generation++
		if err := dbcore.SetMetadataValue(
			ctx, tx, activityrecord.TimezoneActiveKey, target); err != nil {
			return err
		}
		if err := dbcore.SetMetadataValue(
			ctx, tx, activityrecord.TimezoneGenerationKey,
			strconv.FormatInt(current.Generation, 10)); err != nil {
			return err
		}
		result = current
		return nil
	})
	return result, err
}

// CompleteActivityTimezoneTransitionContext commits the completed timezone
// only when the exact active generation is still current and no pending queue
// generation exists.
func (r *Repository) CompleteActivityTimezoneTransitionContext(
	ctx context.Context,
	observed activityrecord.TimezoneTransition,
) error {
	if !observed.Active || observed.Generation <= 0 ||
		strings.TrimSpace(observed.Target) == "" {
		return fmt.Errorf("%w: active timezone transition is required",
			activityrecord.ErrInvalid)
	}
	return r.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := tx.LockIdentityMutation(ctx); err != nil {
			return err
		}
		current, err := activityrecord.ReadTimezoneTransition(ctx, tx)
		if err != nil {
			return err
		}
		if current != observed {
			return &ErrProjectionStale{
				Reason: "timezone transition changed",
			}
		}
		var pending int64
		if err := tx.QueryRowContext(ctx, projectionPendingQuery).Scan(&pending); err != nil {
			return fmt.Errorf("check pending activity queue: %w", err)
		}
		if pending != 0 {
			return &ErrProjectionStale{
				Reason: "activity queue changed during timezone transition",
			}
		}
		if err := dbcore.SetMetadataValue(
			ctx, tx, activityrecord.TimezoneKey, observed.Target); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM archive_metadata WHERE key = ?`,
			activityrecord.TimezoneActiveKey); err != nil {
			return fmt.Errorf("clear active activity timezone: %w", err)
		}
		return nil
	})
}

// ActivityReconciledRevisionsContext returns the last completely reconciled
// identity epoch. Missing either metadata key is an unreconciled legacy state.
func (r *Repository) ActivityReconciledRevisionsContext(
	ctx context.Context,
) (activityrecord.Revisions, bool, error) {
	var identity, account sql.NullString
	err := r.db.QueryRowContext(ctx, (`
		SELECT
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END)
		FROM archive_metadata
		WHERE key IN (?, ?)
	`),
		activityrecord.ReconciledIdentityRevisionKey,
		activityrecord.ReconciledAccountRevisionKey,
		activityrecord.ReconciledIdentityRevisionKey,
		activityrecord.ReconciledAccountRevisionKey,
	).Scan(&identity, &account)
	if err != nil {
		return activityrecord.Revisions{}, false,
			fmt.Errorf("read reconciled activity revisions: %w", err)
	}
	if !identity.Valid || !account.Valid {
		return activityrecord.Revisions{}, false, nil
	}
	identityValue, identityErr := strconv.ParseInt(identity.String, 10, 64)
	accountValue, accountErr := strconv.ParseInt(account.String, 10, 64)
	if identityErr != nil || accountErr != nil ||
		identityValue < 0 || accountValue < 0 {
		return activityrecord.Revisions{}, false,
			errors.New("read reconciled activity revisions: invalid metadata")
	}
	return activityrecord.Revisions{
		IdentityRevision:        identityValue,
		AccountIdentityRevision: accountValue,
	}, true, nil
}

// CompareAndSetActivityReconciledRevisionsContext records a completed pass
// only while the identity mutation lock proves the current epoch is unchanged.
func (r *Repository) CompareAndSetActivityReconciledRevisionsContext(
	ctx context.Context,
	expected activityrecord.Revisions,
) error {
	if expected.IdentityRevision < 0 || expected.AccountIdentityRevision < 0 {
		return fmt.Errorf("%w: reconciled revisions must be non-negative",
			activityrecord.ErrInvalid)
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
		if identity != expected.IdentityRevision ||
			account != expected.AccountIdentityRevision {
			return &ErrProjectionStale{
				Reason: "identity epoch changed before reconciliation",
			}
		}
		if err := dbcore.SetMetadataValue(ctx, tx,
			activityrecord.ReconciledIdentityRevisionKey,
			strconv.FormatInt(identity, 10)); err != nil {
			return err
		}
		if err := dbcore.SetMetadataValue(ctx, tx,
			activityrecord.ReconciledAccountRevisionKey,
			strconv.FormatInt(account, 10)); err != nil {
			return err
		}
		req, err := activityrecord.ReadRequirement(ctx, tx)
		if err != nil {
			return err
		}
		for _, entry := range req.SourceAccountRevisions {
			if entry.Revision > account {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM archive_metadata WHERE key = ?`,
				activityrecord.SourceAccountRevisionKey(entry.SourceID),
			); err != nil {
				return fmt.Errorf("clear reconciled source account revision: %w", err)
			}
		}
		return nil
	})
}

func (r *Repository) ContactRevisionsContext(
	ctx context.Context,
) (activityrecord.Revisions, error) {
	var revisions activityrecord.Revisions
	err := r.db.QueryRowContext(ctx, `
		SELECT
			COALESCE(MAX(CASE WHEN key = 'identity_revision'
				THEN CAST(value AS BIGINT) END), 0),
			COALESCE(MAX(CASE WHEN key = 'account_identity_revision'
				THEN CAST(value AS BIGINT) END), 0)
		FROM archive_metadata
		WHERE key IN ('identity_revision', 'account_identity_revision')
	`).Scan(
		&revisions.IdentityRevision,
		&revisions.AccountIdentityRevision,
	)
	if err != nil {
		return activityrecord.Revisions{}, fmt.Errorf("read contact revisions: %w", err)
	}
	return revisions, nil
}
