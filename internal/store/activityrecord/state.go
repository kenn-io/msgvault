package activityrecord

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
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
	GlobalIdentityRevisionKey     = "activity_spine_global_identity_revision"
	GlobalAccountRevisionKey      = "activity_spine_global_account_identity_revision"
	SourceAccountRevisionPrefix   = "activity_spine_source_account_revision:"
	SourceAccountRevisionLike     = `activity\_spine\_source\_account\_revision:%`
)

// SourceAccountRevisionKey returns the archive_metadata key tracking the
// minimum account-identity revision required for one source's activity events.
func SourceAccountRevisionKey(sourceID int64) string {
	return SourceAccountRevisionPrefix + strconv.FormatInt(sourceID, 10)
}

// SourceAccountRevision pairs a source with the minimum
// projected_account_identity_revision required for its events.
type SourceAccountRevision struct {
	SourceID int64
	Revision int64
}

// Revisions is the identity epoch against which contact state was
// classified.
type Revisions struct {
	IdentityRevision        int64
	AccountIdentityRevision int64
}

// Requirement captures the global and per-source revision floors the activity
// spine must satisfy. Global floors lag Current after scoped single-person or
// single-source mutations so unrelated events and contacts remain fresh.
type Requirement struct {
	Current                Revisions
	GlobalIdentityRevision int64
	GlobalAccountRevision  int64
	Reconciled             Revisions
	ReconciledOK           bool
	SourceAccountRevisions []SourceAccountRevision
}

// GlobalReconciled reports whether every archive-wide identity floor has been
// reconciled. Source-scoped account changes may still be pending.
func (r Requirement) GlobalReconciled() bool {
	return r.ReconciledOK &&
		r.Reconciled.IdentityRevision >= r.GlobalIdentityRevision &&
		r.Reconciled.AccountIdentityRevision >= r.GlobalAccountRevision
}

// PendingSourceAccountRevisions returns source-scoped account-identity floors
// not yet covered by the reconciled account revision.
func (r Requirement) PendingSourceAccountRevisions() []SourceAccountRevision {
	if len(r.SourceAccountRevisions) == 0 {
		return nil
	}
	pending := make([]SourceAccountRevision, 0, len(r.SourceAccountRevisions))
	for _, entry := range r.SourceAccountRevisions {
		if !r.ReconciledOK || entry.Revision > r.Reconciled.AccountIdentityRevision {
			pending = append(pending, entry)
		}
	}
	return pending
}

// ReadRequirement reads the current revisions, reconciled watermarks, global
// activity floors, and any source-scoped account-identity requirements.
func ReadRequirement(
	ctx context.Context,
	q dbcore.Querier,
) (Requirement, error) {
	var (
		currentIdentity, currentAccount       sql.NullString
		globalIdentity, globalAccount         sql.NullString
		reconciledIdentity, reconciledAccount sql.NullString
	)
	err := q.QueryRowContext(ctx, `
		SELECT
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END),
			MAX(CASE WHEN key = ? THEN value END)
		FROM archive_metadata
		WHERE key IN (?, ?, ?, ?, ?, ?)
	`,
		dbcore.IdentityRevisionKey,
		dbcore.AccountIdentityRevisionKey,
		GlobalIdentityRevisionKey,
		GlobalAccountRevisionKey,
		ReconciledIdentityRevisionKey,
		ReconciledAccountRevisionKey,
		dbcore.IdentityRevisionKey,
		dbcore.AccountIdentityRevisionKey,
		GlobalIdentityRevisionKey,
		GlobalAccountRevisionKey,
		ReconciledIdentityRevisionKey,
		ReconciledAccountRevisionKey,
	).Scan(
		&currentIdentity, &currentAccount,
		&globalIdentity, &globalAccount,
		&reconciledIdentity, &reconciledAccount,
	)
	if err != nil {
		return Requirement{}, fmt.Errorf("read activity revision requirements: %w", err)
	}
	var req Requirement
	if req.Current.IdentityRevision, err = parseOptionalRevision(dbcore.IdentityRevisionKey, currentIdentity); err != nil {
		return Requirement{}, err
	}
	if req.Current.AccountIdentityRevision, err = parseOptionalRevision(dbcore.AccountIdentityRevisionKey, currentAccount); err != nil {
		return Requirement{}, err
	}
	if globalIdentity.Valid {
		if req.GlobalIdentityRevision, err = parseOptionalRevision(GlobalIdentityRevisionKey, globalIdentity); err != nil {
			return Requirement{}, err
		}
	} else {
		req.GlobalIdentityRevision = req.Current.IdentityRevision
	}
	if globalAccount.Valid {
		if req.GlobalAccountRevision, err = parseOptionalRevision(GlobalAccountRevisionKey, globalAccount); err != nil {
			return Requirement{}, err
		}
	} else {
		req.GlobalAccountRevision = req.Current.AccountIdentityRevision
	}
	if reconciledIdentity.Valid && reconciledAccount.Valid {
		if req.Reconciled.IdentityRevision, err = parseOptionalRevision(ReconciledIdentityRevisionKey, reconciledIdentity); err != nil {
			return Requirement{}, err
		}
		if req.Reconciled.AccountIdentityRevision, err = parseOptionalRevision(ReconciledAccountRevisionKey, reconciledAccount); err != nil {
			return Requirement{}, err
		}
		req.ReconciledOK = true
	}

	rows, err := q.QueryContext(ctx, `
		SELECT key, value
		FROM archive_metadata
		WHERE key LIKE ? ESCAPE '\'
		ORDER BY key
	`, SourceAccountRevisionLike)
	if err != nil {
		return Requirement{}, fmt.Errorf("read source activity account revisions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return Requirement{}, fmt.Errorf("scan source activity account revision: %w", err)
		}
		if !strings.HasPrefix(key, SourceAccountRevisionPrefix) {
			continue
		}
		rawSourceID := strings.TrimPrefix(key, SourceAccountRevisionPrefix)
		sourceID, parseErr := strconv.ParseInt(rawSourceID, 10, 64)
		if parseErr != nil || sourceID <= 0 {
			return Requirement{}, fmt.Errorf("parse source activity account revision key %q", key)
		}
		rev, parseErr := strconv.ParseInt(value, 10, 64)
		if parseErr != nil || rev < 0 {
			return Requirement{}, fmt.Errorf("parse archive metadata %q revision %q", key, value)
		}
		req.SourceAccountRevisions = append(req.SourceAccountRevisions, SourceAccountRevision{
			SourceID: sourceID,
			Revision: rev,
		})
	}
	if err := rows.Err(); err != nil {
		return Requirement{}, fmt.Errorf("iterate source activity account revisions: %w", err)
	}
	slices.SortFunc(req.SourceAccountRevisions, func(a, b SourceAccountRevision) int {
		switch {
		case a.SourceID < b.SourceID:
			return -1
		case a.SourceID > b.SourceID:
			return 1
		default:
			return 0
		}
	})
	return req, nil
}

func parseOptionalRevision(key string, value sql.NullString) (int64, error) {
	if !value.Valid {
		return 0, nil
	}
	revision, err := strconv.ParseInt(value.String, 10, 64)
	if err != nil || revision < 0 {
		return 0, fmt.Errorf("parse archive metadata %q revision %q", key, value.String)
	}
	return revision, nil
}

func EpochReconciled(
	ctx context.Context,
	q dbcore.Querier,
	revisions Revisions,
) (bool, error) {
	req, err := ReadRequirement(ctx, q)
	if err != nil {
		return false, err
	}
	return req.GlobalReconciled() &&
		req.Reconciled.IdentityRevision >= revisions.IdentityRevision &&
		req.Reconciled.AccountIdentityRevision >= revisions.AccountIdentityRevision &&
		len(req.PendingSourceAccountRevisions()) == 0, nil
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
