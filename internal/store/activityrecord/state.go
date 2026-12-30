package activityrecord

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

const (
	WatermarkKey             = "activity_spine_watermark"
	TimezoneKey              = "activity_spine_timezone"
	TimezoneActiveKey        = "activity_spine_timezone_active"
	TimezoneGenerationKey    = "activity_spine_timezone_generation"
	DirectLimitKey           = "activity_spine_max_direct_counterparts"
	DirectLimitActiveKey     = "activity_spine_max_direct_counterparts_active"
	DirectLimitGenerationKey = "activity_spine_max_direct_counterparts_generation"
)

// ProjectionPendingSQL includes roster changes awaiting message expansion.
const ProjectionPendingSQL = `EXISTS (
    SELECT 1 FROM activity_projection_queue WHERE revision > processed_revision
) OR EXISTS (SELECT 1 FROM activity_projection_conversation_queue)`

func Watermark(ctx context.Context, queryer dbcore.RowQuerier) (int64, error) {
	value, err := dbcore.MetadataValue(ctx, queryer, WatermarkKey)
	if err != nil {
		return 0, err
	}
	if value == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid activity watermark %q: %w", value, err)
	}
	if parsed < 0 {
		return 0, fmt.Errorf("invalid activity watermark %q: must be non-negative", value)
	}
	return parsed, nil
}

// TimezoneTransition is the exact persisted timezone generation
// observed by a candidate. Target is the active target while Active is true,
// otherwise it is the last completed timezone (and may be empty on a legacy
// archive).
type TimezoneTransition struct {
	Active     bool
	Target     string
	Generation int64
}

// DirectLimitTransition is the exact persisted classification-policy
// generation observed by a projection batch. Active transitions are replayed
// after a crash before a differently configured worker can claim its target.
type DirectLimitTransition struct {
	Active     bool
	Target     int
	Generation int64
}

func ReadDirectLimitTransition(
	ctx context.Context,
	queryer dbcore.RowQuerier,
) (DirectLimitTransition, error) {
	var completed, active, generationValue sql.NullString
	err := queryer.QueryRowContext(ctx, (`
		SELECT
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END)
		FROM archive_metadata
		WHERE key IN (?, ?, ?)
	`),
		DirectLimitKey,
		DirectLimitActiveKey,
		DirectLimitGenerationKey,
		DirectLimitKey,
		DirectLimitActiveKey,
		DirectLimitGenerationKey,
	).Scan(&completed, &active, &generationValue)
	if err != nil {
		return DirectLimitTransition{},
			fmt.Errorf("read direct-counterpart transition: %w", err)
	}
	var generation int64
	if generationValue.Valid {
		generation, err = strconv.ParseInt(generationValue.String, 10, 64)
		if err != nil || generation < 0 {
			return DirectLimitTransition{},
				fmt.Errorf("read direct-counterpart transition: invalid generation %q",
					generationValue.String)
		}
	}
	value := completed
	isActive := active.Valid
	if isActive {
		value = active
		if generation <= 0 {
			return DirectLimitTransition{},
				errors.New("read direct-counterpart transition: active generation must be positive")
		}
	}
	var target int
	if value.Valid {
		target, err = strconv.Atoi(value.String)
		if err != nil || target <= 0 {
			return DirectLimitTransition{},
				fmt.Errorf("read direct-counterpart transition: invalid target %q", value.String)
		}
	}
	return DirectLimitTransition{
		Active: isActive, Target: target, Generation: generation,
	}, nil
}

func ReadTimezoneTransition(
	ctx context.Context,
	queryer dbcore.RowQuerier,
) (TimezoneTransition, error) {
	var completed, active sql.NullString
	var generationValue sql.NullString
	err := queryer.QueryRowContext(ctx, (`
		SELECT
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END)
		FROM archive_metadata
		WHERE key IN (?, ?, ?)
	`),
		TimezoneKey,
		TimezoneActiveKey,
		TimezoneGenerationKey,
		TimezoneKey,
		TimezoneActiveKey,
		TimezoneGenerationKey,
	).Scan(&completed, &active, &generationValue)
	if err != nil {
		return TimezoneTransition{},
			fmt.Errorf("read activity timezone transition: %w", err)
	}
	var generation int64
	if generationValue.Valid {
		parsed, parseErr := strconv.ParseInt(generationValue.String, 10, 64)
		if parseErr != nil || parsed < 0 {
			return TimezoneTransition{},
				fmt.Errorf("read activity timezone transition: invalid generation %q",
					generationValue.String)
		}
		generation = parsed
	}
	if active.Valid {
		if generation <= 0 {
			return TimezoneTransition{},
				errors.New("read activity timezone transition: active generation must be positive")
		}
		if _, zoneErr := time.LoadLocation(active.String); zoneErr != nil {
			return TimezoneTransition{},
				fmt.Errorf("read activity timezone transition: invalid active timezone %q: %w",
					active.String, zoneErr)
		}
		return TimezoneTransition{
			Active: true, Target: active.String, Generation: generation,
		}, nil
	}
	if completed.Valid && completed.String != "" {
		if _, zoneErr := time.LoadLocation(completed.String); zoneErr != nil {
			return TimezoneTransition{},
				fmt.Errorf("read activity timezone transition: invalid completed timezone %q: %w",
					completed.String, zoneErr)
		}
	}
	return TimezoneTransition{
		Target: completed.String, Generation: generation,
	}, nil
}

const (
	ReconciledIdentityRevisionKey = "activity_spine_reconciled_identity_revision"
	ReconciledAccountRevisionKey  = "activity_spine_reconciled_account_identity_revision"
)

// Revisions is the identity epoch against which contact state was
// classified.
type Revisions struct {
	IdentityRevision        int64
	AccountIdentityRevision int64
}

func EpochReconciled(
	ctx context.Context,
	q dbcore.RowQuerier,
	revisions Revisions,
) (bool, error) {
	identity, identityOK, err := metadataRevision(
		ctx, q, ReconciledIdentityRevisionKey)
	if err != nil {
		return false, err
	}
	account, accountOK, err := metadataRevision(
		ctx, q, ReconciledAccountRevisionKey)
	if err != nil {
		return false, err
	}
	return identityOK && accountOK &&
		identity == revisions.IdentityRevision &&
		account == revisions.AccountIdentityRevision, nil
}

func metadataRevision(
	ctx context.Context,
	q dbcore.RowQuerier,
	key string,
) (int64, bool, error) {
	var value string
	err := q.QueryRowContext(ctx,
		`SELECT value FROM archive_metadata WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read archive metadata %q: %w", key, err)
	}
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil || revision < 0 {
		return 0, false, fmt.Errorf("parse archive metadata %q revision %q",
			key, value)
	}
	return revision, true, nil
}

// LockQueueFreshness closes PostgreSQL's READ COMMITTED
// phantom window between observing an empty projection queue and publishing
// fresh contact state. Trigger inserts take ROW EXCLUSIVE and therefore wait
// behind this SHARE lock. The identity-mutation row must always be locked
// first, matching BeginExclusive's global PostgreSQL lock order.
//
// SQLite writer transactions already serialize the queue observation and
// contact-state write, so no extra statement is required there.
func LockQueueFreshness(
	ctx context.Context,
	tx dbcore.BoundTx,
) error {
	if !tx.Postgres {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`LOCK TABLE activity_projection_queue, activity_projection_conversation_queue IN SHARE MODE`); err != nil {
		return fmt.Errorf("lock activity projection queue freshness: %w", err)
	}
	return nil
}

func LockMessages(
	ctx context.Context, tx dbcore.BoundTx, label string, messageIDs []int64,
) error {
	for start := 0; start < len(messageIDs); start += CandidateIDChunk {
		chunk := messageIDs[start:min(start+CandidateIDChunk, len(messageIDs))]
		if err := dbcore.LockRows(ctx, tx, `SELECT id FROM messages
			WHERE id IN (`+dbcore.Placeholders(len(chunk))+`) ORDER BY id`,
			label, 1, chunk); err != nil {
			return err
		}
	}
	return nil
}

func RequeueSQL(selectIDs string) string {
	return `INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		` + selectIDs + `
		ON CONFLICT(message_id) DO UPDATE SET
			revision = activity_projection_queue.revision + 1,
			queued_at = CURRENT_TIMESTAMP`
}
