package ledger

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// TriggerInput is one durable, coalescing publication for an exact
// person and immutable provider policy. Callers supply the generation owned by
// the mutation that made the work necessary.
type TriggerInput struct {
	PersonID           int64
	ProfileFingerprint string
	Kind               personenrichment.TriggerKind
	Generation         string
	DueAt              time.Time
}

func ValidateTrigger(input TriggerInput) error {
	if input.PersonID <= 0 || !dbcore.ValidLowerSHA256(input.ProfileFingerprint) ||
		strings.TrimSpace(input.Generation) == "" || input.DueAt.IsZero() {
		return errors.New("person enrichment trigger input is invalid")
	}
	if _, err := TriggerMask(input.Kind); err != nil {
		return err
	}
	return nil
}

func PutWork(
	ctx context.Context, execer dbcore.Querier, input TriggerInput,
) error {
	mask, err := TriggerMask(input.Kind)
	if err != nil {
		return err
	}
	_, err = execer.ExecContext(ctx, `
		INSERT INTO person_enrichment_work
			(person_id, profile_fingerprint, trigger_mask, trigger_generation, due_at)
		VALUES (?, ?, ?, ?, ?)`+WorkConflictClause,
		input.PersonID, input.ProfileFingerprint, mask,
		strings.TrimSpace(input.Generation), input.DueAt.UTC())
	if err != nil {
		return fmt.Errorf("put person enrichment trigger: %w", err)
	}
	return nil
}

// ForceInvalidate is reserved for mutations that change a
// person's identity boundary. Unlike consent/tracking cancellation, it fences
// actively leased attempts: their prepared results must never be applicable to
// the post-merge or post-split person.
func ForceInvalidate(
	ctx context.Context, tx dbcore.BoundTx, clock func() time.Time, personID int64,
) error {
	if err := RejectDispatchInProgress(ctx, tx, clock, personID, ""); err != nil {
		return err
	}
	now := clock()
	workRows, err := tx.QueryContext(ctx, `SELECT profile_fingerprint
		FROM person_enrichment_work WHERE person_id = ?
		ORDER BY profile_fingerprint`+tx.SelectForUpdate(), personID)
	if err != nil {
		return fmt.Errorf("lock force-invalidated person enrichment work: %w", err)
	}
	for workRows.Next() {
		var fingerprint string
		if err := workRows.Scan(&fingerprint); err != nil {
			_ = workRows.Close()
			return fmt.Errorf("scan force-invalidated person enrichment work: %w", err)
		}
	}
	if err := workRows.Err(); err != nil {
		_ = workRows.Close()
		return fmt.Errorf("iterate force-invalidated person enrichment work: %w", err)
	}
	if err := workRows.Close(); err != nil {
		return fmt.Errorf("close force-invalidated person enrichment work: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM person_enrichment_attempts
		WHERE person_id = ?
		  AND state IN ('queued','starting','pending','retry_wait','uncertain_start')
		ORDER BY id`+tx.SelectForUpdate(), personID)
	if err != nil {
		return fmt.Errorf("list force-invalidated person enrichment attempts: %w", err)
	}
	attemptIDs := make([]int64, 0)
	for rows.Next() {
		var attemptID int64
		if err := rows.Scan(&attemptID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan force-invalidated person enrichment attempt: %w", err)
		}
		attemptIDs = append(attemptIDs, attemptID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate force-invalidated person enrichment attempts: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close force-invalidated person enrichment attempts: %w", err)
	}
	for _, attemptID := range attemptIDs {
		if _, err := ReconcileCost(
			ctx, tx, attemptID, personenrichment.Cost{}, true, now,
		); err != nil {
			return fmt.Errorf("reconcile force-invalidated person enrichment attempt: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
		SET state = 'terminal', completed_at = ?, failure_class = ?,
		    next_action_at = NULL, lease_owner = NULL, lease_until = NULL
		WHERE person_id = ?
		  AND state IN ('queued','starting','pending','retry_wait','uncertain_start')`,
		now, string(personenrichment.FailurePolicy), personID); err != nil {
		return fmt.Errorf("force-invalidate person enrichment attempts: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM person_enrichment_work WHERE person_id = ?`, personID); err != nil {
		return fmt.Errorf("force-invalidate person enrichment work: %w", err)
	}
	return nil
}

func RejectDispatchInProgress(
	ctx context.Context, tx dbcore.BoundTx, clock func() time.Time, personID int64, fingerprint string,
) error {
	// Callers hold the authority gate or the person row lock. Provider calls
	// record an explicit marker, and polls keep their durable lease until the
	// call settles. The matching locks make both checks stable against a
	// concurrent authorization commit.
	where := "person_id = ?"
	args := []any{personID}
	if fingerprint != "" {
		where += " AND profile_fingerprint = ?"
		args = append(args, fingerprint)
	}
	now := clock()
	args = append(args, now, now)
	var dispatching bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_enrichment_attempts
		WHERE `+where+` AND (
			(state = 'starting' AND dispatch_authorized_at IS NOT NULL
				AND lease_owner IS NOT NULL AND lease_until > ?)
			OR (state = 'pending' AND dispatch_authorized_at IS NOT NULL
				AND lease_owner IS NOT NULL AND lease_until > ?)
		))`,
		args...).Scan(&dispatching); err != nil {
		return fmt.Errorf("check person enrichment dispatch in progress: %w", err)
	}
	if dispatching {
		return ErrDispatchInProgress
	}
	return nil
}

var ErrDispatchInProgress = errors.New("person enrichment provider dispatch is in progress")
