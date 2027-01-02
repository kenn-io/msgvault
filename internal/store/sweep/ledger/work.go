package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

type lockKind uint8

const (
	lockDailyUsage lockKind = iota + 1
	lockBatch
	lockWork
)

type lockCoordinate struct {
	kind        lockKind
	value       string
	ordinal     int
	callOrdinal int
	personID    int64
}

func usageWorkLockPlan(
	coordinates []Coordinate, personID int64,
) []lockCoordinate {
	days := make([]string, 0, len(coordinates))
	for _, coordinate := range coordinates {
		days = append(days, coordinate.Day)
	}
	slices.Sort(days)
	days = slices.Compact(days)
	coordinates = append([]Coordinate(nil), coordinates...)
	slices.SortFunc(coordinates, func(a, b Coordinate) int {
		if a.Ordinal != b.Ordinal {
			return a.Ordinal - b.Ordinal
		}
		return a.CallOrdinal - b.CallOrdinal
	})
	plan := make([]lockCoordinate, 0, len(days)+len(coordinates)+1)
	for _, day := range days {
		plan = append(plan, lockCoordinate{kind: lockDailyUsage, value: day})
	}
	for _, coordinate := range coordinates {
		plan = append(plan, lockCoordinate{kind: lockBatch,
			value: coordinate.Day, ordinal: coordinate.Ordinal,
			callOrdinal: coordinate.CallOrdinal})
	}
	if personID > 0 {
		plan = append(plan, lockCoordinate{kind: lockWork, personID: personID})
	}
	return plan
}

// LockLeasedAttempt takes the same work row as claim before locking the
// attempt on PostgreSQL. Keep the lease decision separate from the lock:
// failure replay can be valid after the original lease has ended.
func LockLeasedAttempt(ctx context.Context, tx dbcore.BoundTx, attemptID string, lease peoplesweep.Lease) (Attempt, error) {
	var current bool
	if tx.Postgres {
		var err error
		current, err = LockWork(ctx, tx, lease)
		if err != nil {
			return Attempt{}, err
		}
	}
	a, err := LockAttempt(ctx, tx, attemptID)
	a.leaseCurrent = current
	return a, err
}

// LockUsageAndCheckLease locks days in date order and batches in call order.
// SQLite already holds the writer lock and checks the lease last as before.
func (a Attempt) LockUsageAndCheckLease(
	ctx context.Context, tx dbcore.BoundTx, attemptID string,
	coordinates []Coordinate, lease peoplesweep.Lease,
) (bool, error) {
	for _, coordinate := range usageWorkLockPlan(coordinates, lease.PersonID) {
		switch coordinate.kind {
		case lockDailyUsage:
			if _, err := LockDailyUsage(ctx, tx, coordinate.value); err != nil {
				return false, err
			}
		case lockBatch:
			if _, found, err := LoadBatch(
				ctx, tx, attemptID, coordinate.ordinal, coordinate.callOrdinal,
				tx.Postgres); err != nil {
				return false, err
			} else if !found {
				return false, errors.New("person sweep lock plan batch is missing")
			}
		case lockWork:
			if !tx.Postgres {
				return LockWork(ctx, tx, lease)
			}
		}
	}
	return a.leaseCurrent, nil
}

func LockWork(
	ctx context.Context, tx dbcore.BoundTx, lease peoplesweep.Lease,
) (bool, error) {
	if !tx.Postgres {
		if _, err := tx.ExecContext(ctx, `UPDATE person_sweep_work SET person_id = person_id
			WHERE person_id = ?`, lease.PersonID); err != nil {
			return false, err
		}
	}
	query := `SELECT lease_owner, lease_fence, COALESCE(lease_until > ` + tx.Now() + `, FALSE)
		FROM person_sweep_work WHERE person_id = ?`
	if tx.Postgres {
		query += " FOR UPDATE"
	}
	var owner string
	var fence int64
	var live bool
	if err := tx.QueryRowContext(ctx, query, lease.PersonID).Scan(&owner, &fence, &live); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("lock person sweep work: %w", err)
	}
	return live && owner == lease.WorkerID && fence == lease.Fence, nil
}

// WorkCompletion releases a claim independently of whether it
// produced an inference generation.
type WorkCompletion struct {
	Lease              peoplesweep.Lease
	ProgramFingerprint string
	CatalogFingerprint string
	DeferredCursorWork bool
	BriefFailureClass  peoplesweep.FailureClass
	BriefRetryAt       time.Time
}

func FinishWork(
	ctx context.Context, tx dbcore.BoundTx, request WorkCompletion,
) (int, error) {
	remaining := request.DeferredCursorWork
	var err error
	if !remaining {
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_sweep_cursors c WHERE c.person_id = ?
		AND c.program_fingerprint = ? AND c.catalog_fingerprint = ?
		AND (c.backstop_upper_key <> '' OR
		(c.reconciliation_complete = FALSE AND c.reconcile_after_key <> c.reconcile_upper_key) OR EXISTS (
			SELECT 1 FROM person_sweep_changes ch WHERE ch.person_id = c.person_id
			AND ch.source_lane = c.source_lane AND ch.sequence > c.optimistic_sequence)))`,
			request.Lease.PersonID, request.ProgramFingerprint,
			request.CatalogFingerprint).Scan(&remaining)
	}
	if err != nil {
		return 0, fmt.Errorf("check remaining person sweep work: %w", err)
	}
	var result sql.Result
	if request.BriefFailureClass != "" {
		// Extraction has committed, but the brief still needs a retry. Keep its
		// delay and failure count on the existing work row so reconciliation
		// cannot immediately publish the same brief again.
		result, err = tx.ExecContext(ctx, `UPDATE person_sweep_work
			SET available_at = ?, attempt_count = attempt_count + 1,
			last_failure_class = ?, lease_owner = '', lease_until = NULL,
			updated_at = `+tx.Now()+`
			WHERE person_id = ? AND lease_owner = ? AND lease_fence = ?`,
			tx.TimestampParam(request.BriefRetryAt), request.BriefFailureClass,
			request.Lease.PersonID, request.Lease.WorkerID, request.Lease.Fence)
	} else if remaining {
		result, err = tx.ExecContext(ctx, `UPDATE person_sweep_work SET available_at = `+tx.Now()+`,
			lease_owner = '', lease_until = NULL, attempt_count = 0, last_failure_class = '', updated_at = `+tx.Now()+`
			WHERE person_id = ? AND lease_owner = ? AND lease_fence = ?`, request.Lease.PersonID,
			request.Lease.WorkerID, request.Lease.Fence)
	} else {
		result, err = tx.ExecContext(ctx, `DELETE FROM person_sweep_work
			WHERE person_id = ? AND lease_owner = ? AND lease_fence = ?`, request.Lease.PersonID,
			request.Lease.WorkerID, request.Lease.Fence)
	}
	if err != nil {
		return 0, fmt.Errorf("finish person sweep work: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return 0, peoplesweep.ErrLeaseLost
	}
	return int(changed), nil
}

func SourceUpperKey(
	ctx context.Context, tx dbcore.BoundTx, lane peoplesweep.SourceClass,
) (string, error) {
	var query string
	switch lane {
	case peoplesweep.SourceConversationText:
		query = `SELECT COALESCE(MAX(id), 0) FROM messages
			WHERE deleted_at IS NULL AND deleted_from_source_at IS NULL
			  AND message_type <> 'meeting_transcript'`
	case peoplesweep.SourceMeetingText:
		query = `SELECT COALESCE(MAX(id), 0) FROM messages
			WHERE deleted_at IS NULL AND deleted_from_source_at IS NULL
			  AND message_type = 'meeting_transcript'`
	case peoplesweep.SourceAttachmentCaption, peoplesweep.SourceAttachmentOCR:
		query = `SELECT COALESCE(MAX(a.id), 0) FROM attachments a
			WHERE EXISTS (SELECT 1 FROM messages m WHERE m.id = a.message_id
			  AND m.deleted_at IS NULL AND m.deleted_from_source_at IS NULL)`
	default:
		return "", fmt.Errorf("capture source upper key: unknown lane %q", lane)
	}
	var upper int64
	if err := tx.QueryRowContext(ctx, query).Scan(&upper); err != nil {
		return "", fmt.Errorf("capture %s upper key: %w", lane, err)
	}
	if upper == 0 {
		return "", nil
	}
	return fmt.Sprintf("%020d", upper), nil
}

func PublishWork(
	ctx context.Context, tx dbcore.BoundTx, personID, dirtyThrough int64, forceAvailable bool,
) error {
	lockSuffix := ""
	if tx.Postgres {
		lockSuffix = " FOR KEY SHARE"
	}
	var trackedPersonID int64
	err := tx.QueryRowContext(ctx, tx.Rebind(`
		SELECT person_id FROM person_tracking WHERE person_id = ?`+lockSuffix),
		personID).Scan(&trackedPersonID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock person %d tracking for sweep publication: %w", personID, err)
	}
	maxExpr := "MAX(person_sweep_work.dirty_through_sequence, excluded.dirty_through_sequence)"
	if tx.Postgres {
		maxExpr = "GREATEST(person_sweep_work.dirty_through_sequence, excluded.dirty_through_sequence)"
	}
	// New activity advances the high water, but must not cancel an active
	// failure delay. Only an explicit force bypasses retry backoff.
	now := tx.Now()
	_, err = tx.ExecContext(ctx, tx.Rebind(fmt.Sprintf(`
		INSERT INTO person_sweep_work
			(person_id, dirty_through_sequence, available_at, attempt_count,
			 last_failure_class, lease_owner, lease_until, lease_fence,
			 created_at, updated_at)
		VALUES (?, ?, %s, 0, '', '', NULL, 0, %s, %s)
		ON CONFLICT (person_id) DO UPDATE SET
			dirty_through_sequence = %s,
			available_at = CASE
				WHEN ? THEN %s
				WHEN person_sweep_work.last_failure_class <> '' AND person_sweep_work.available_at > %s
				THEN person_sweep_work.available_at
				WHEN excluded.dirty_through_sequence > person_sweep_work.dirty_through_sequence
				THEN %s ELSE person_sweep_work.available_at END,
			updated_at = %s`, now, now, now, maxExpr, now, now, now, now)), personID, dirtyThrough, forceAvailable)
	if err != nil {
		return fmt.Errorf("upsert person sweep work: %w", err)
	}
	return nil
}
