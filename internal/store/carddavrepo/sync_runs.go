package carddavrepo

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

const (
	syncRunDefaultLimit       = 25
	syncRunMaxLimit           = 100
	syncRunErrorMessageMax    = 2000
	syncRunRedactedErrorCode  = "unsafe_error_redacted"
	syncRunRedactedError      = "CardDAV sync failed; sensitive details were removed."
	syncRunRestartedErrorCode = "daemon_restarted"
	syncRunRestartedError     = "CardDAV sync stopped because the daemon restarted."
)

type SyncTrigger string

const (
	SyncTriggerManual    SyncTrigger = "manual"
	SyncTriggerScheduled SyncTrigger = "scheduled"
)

type SyncRunState string

const (
	SyncRunRunning   SyncRunState = "running"
	SyncRunSucceeded SyncRunState = "succeeded"
	SyncRunFailed    SyncRunState = "failed"
	SyncRunCancelled SyncRunState = "cancelled"
	SyncRunPartial   SyncRunState = "partial"
)

type SyncRunStart struct {
	AccountID int64
	Trigger   SyncTrigger
	Full      bool
}

type SyncRunFinish struct {
	State            SyncRunState
	Books            int64
	Created          int64
	Updated          int64
	Removed          int64
	BindingConflicts *int64
	ErrorCode        string
	ErrorMessage     string
}

type SyncRun struct {
	AccountID        int64
	ID               int64
	Trigger          SyncTrigger
	Full             bool
	State            SyncRunState
	StartedAt        time.Time
	FinishedAt       *time.Time
	Books            int64
	Created          int64
	Updated          int64
	Removed          int64
	BindingConflicts *int64
	ErrorCode        string
	ErrorMessage     string
}

type SyncStatus struct {
	Active           *SyncRun
	Latest           *SyncRun
	LatestSuccessful *SyncRun
}

var (
	ErrSyncActive        = errors.New("CardDAV sync already active")
	ErrSyncRunInvalid    = errors.New("invalid CardDAV sync run")
	ErrSyncRunNotFound   = errors.New("CardDAV sync run not found")
	ErrSyncRunTransition = errors.New("invalid CardDAV sync run transition")
)

var (
	syncRunErrorCodePattern        = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	syncRunCredentialMarkerPattern = regexp.MustCompile(
		`(?i)(api[[:space:]_-]*key|access[[:space:]_-]*token|refresh[[:space:]_-]*token|credential)`,
	)
)

const syncRunColumns = `id, account_id, trigger, full_sync, state, started_at, finished_at,
	books, created, updated, removed, binding_conflicts, error_code, error_message`

func (r *Repository) StartSyncRun(
	ctx context.Context, input SyncRunStart,
) (*SyncRun, error) {
	if input.Trigger != SyncTriggerManual && input.Trigger != SyncTriggerScheduled {
		return nil, fmt.Errorf("%w: trigger must be manual or scheduled", ErrSyncRunInvalid)
	}
	if input.AccountID < 1 {
		return nil, fmt.Errorf("%w: account ID must be positive", ErrSyncRunInvalid)
	}
	var run *SyncRun
	err := r.core.Write(ctx, "start CardDAV sync run", func(tx dbcore.Tx) error {
		row := tx.QueryRowContext(ctx, `INSERT INTO carddav_sync_runs (account_id, trigger, full_sync, state)
			VALUES (?, ?, ?, 'running') RETURNING `+syncRunColumns, input.AccountID, input.Trigger, input.Full)
		var err error
		run, err = scanSyncRun(row)
		if err != nil {
			if r.core.IsConflictError(err) {
				return ErrSyncActive
			}
			return fmt.Errorf("insert CardDAV sync run: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

func (r *Repository) FinishSyncRun(
	ctx context.Context, runID int64, input SyncRunFinish,
) (*SyncRun, error) {
	if runID <= 0 {
		return nil, fmt.Errorf("%w: run ID must be positive", ErrSyncRunInvalid)
	}
	code, message, err := validateSyncRunFinish(input)
	if err != nil {
		return nil, err
	}
	var run *SyncRun
	err = r.core.Write(ctx, "finish CardDAV sync run", func(tx dbcore.Tx) error {
		row := tx.QueryRowContext(ctx, fmt.Sprintf(`UPDATE carddav_sync_runs SET
			state = ?, finished_at = %s, books = ?, created = ?, updated = ?, removed = ?,
			binding_conflicts = ?, error_code = ?, error_message = ?
			WHERE id = ? AND state = 'running' RETURNING %s`, r.core.Now(), syncRunColumns),
			input.State, input.Books, input.Created, input.Updated, input.Removed, input.BindingConflicts, code, message, runID)
		run, err = scanSyncRun(row)
		if errors.Is(err, sql.ErrNoRows) {
			var state SyncRunState
			lookupErr := tx.QueryRowContext(ctx, `SELECT state FROM carddav_sync_runs WHERE id = ?`, runID).Scan(&state)
			if errors.Is(lookupErr, sql.ErrNoRows) {
				return ErrSyncRunNotFound
			}
			if lookupErr != nil {
				return fmt.Errorf("load CardDAV sync run transition: %w", lookupErr)
			}
			return ErrSyncRunTransition
		}
		if err != nil {
			return fmt.Errorf("finish CardDAV sync run: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

func (r *Repository) SyncStatus(ctx context.Context, accountID int64) (SyncStatus, error) {
	condition := ""
	var args []any
	if accountID != carddavrecord.AllAccounts {
		condition = " AND account_id = ?"
		args = append(args, accountID)
	}
	var status SyncStatus
	err := r.core.ReadSnapshot(ctx, func(q dbcore.Querier) error {
		var err error
		status.Active, err = getSyncRun(ctx, q, `state = 'running'`+condition, args)
		if err != nil {
			return err
		}
		status.Latest, err = getSyncRun(ctx, q, `1 = 1`+condition, args)
		if err != nil {
			return err
		}
		status.LatestSuccessful, err = getSyncRun(ctx, q, `state = 'succeeded'`+condition, args)
		return err
	})
	if err != nil {
		return SyncStatus{}, fmt.Errorf("read CardDAV sync status: %w", err)
	}
	return status, nil
}

func (r *Repository) ListSyncRuns(
	ctx context.Context, limit int, beforeID *int64, accountID int64,
) ([]SyncRun, error) {
	if limit == 0 {
		limit = syncRunDefaultLimit
	}
	if limit < 1 || limit > syncRunMaxLimit || (beforeID != nil && *beforeID <= 0) {
		return nil, fmt.Errorf("%w: limit must be 1-100 and before ID positive", ErrSyncRunInvalid)
	}
	query := `SELECT ` + syncRunColumns + ` FROM carddav_sync_runs WHERE 1 = 1`
	args := make([]any, 0, 2)
	if beforeID != nil {
		query += ` AND id < ?`
		args = append(args, *beforeID)
	}
	if accountID != carddavrecord.AllAccounts {
		query += ` AND account_id = ?`
		args = append(args, accountID)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := r.core.QueryContext(ctx, r.core.Rebind(query), args...)
	if err != nil {
		return nil, fmt.Errorf("list CardDAV sync runs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	runs := make([]SyncRun, 0, limit)
	for rows.Next() {
		run, scanErr := scanSyncRun(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan CardDAV sync run: %w", scanErr)
		}
		runs = append(runs, *run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate CardDAV sync runs: %w", err)
	}
	return runs, nil
}

// RecoverSyncRuns terminalizes runs whose owning process ended
// before recording a terminal outcome. Call once during daemon startup after
// schema initialization and before accepting new CardDAV work.
func (r *Repository) RecoverSyncRuns(ctx context.Context) (int64, error) {
	var recovered int64
	err := r.core.Write(ctx, "recover CardDAV sync runs", func(tx dbcore.Tx) error {
		result, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE carddav_sync_runs SET
			state = CASE WHEN created > 0 OR updated > 0 OR removed > 0
			             THEN 'partial' ELSE 'failed' END,
			finished_at = %s, error_code = ?, error_message = ?
			WHERE state = 'running'`, r.core.Now()),
			syncRunRestartedErrorCode, syncRunRestartedError)
		if err != nil {
			return fmt.Errorf("recover CardDAV sync runs: %w", err)
		}
		recovered, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count recovered CardDAV sync runs: %w", err)
		}
		return nil
	})
	if err != nil {
		return recovered, err
	}
	return recovered, nil
}

func validateSyncRunFinish(input SyncRunFinish) (string, string, error) {
	if input.State != SyncRunSucceeded && input.State != SyncRunFailed &&
		input.State != SyncRunCancelled && input.State != SyncRunPartial {
		return "", "", fmt.Errorf("%w: state must be terminal", ErrSyncRunInvalid)
	}
	if input.Books < 0 || input.Created < 0 || input.Updated < 0 || input.Removed < 0 {
		return "", "", fmt.Errorf("%w: counters must be nonnegative", ErrSyncRunInvalid)
	}
	if input.BindingConflicts != nil && *input.BindingConflicts < 0 {
		return "", "", fmt.Errorf("%w: binding conflict count must be nonnegative", ErrSyncRunInvalid)
	}
	code := strings.TrimSpace(input.ErrorCode)
	message := strings.TrimSpace(strings.ToValidUTF8(input.ErrorMessage, "�"))
	if input.State == SyncRunSucceeded {
		if code != "" || message != "" {
			return "", "", fmt.Errorf("%w: successful runs cannot have errors", ErrSyncRunInvalid)
		}
		return "", "", nil
	}
	if !syncRunErrorCodePattern.MatchString(code) {
		return "", "", fmt.Errorf("%w: terminal failure code is invalid", ErrSyncRunInvalid)
	}
	// These fixed repair messages contain a credential marker. Discard
	// caller-supplied details before the generic redaction check.
	switch code {
	case "google_authorization_required":
		return code, "Google Contacts authorization is required. Connect Google in CardDAV account settings.", nil
	case "microsoft_authorization_required":
		return code, "Microsoft Contacts authorization is required. Sign in with Microsoft in CardDAV account settings, then test the connection.", nil
	}
	if syncRunMessageUnsafe(code) || syncRunMessageUnsafe(message) {
		return syncRunRedactedErrorCode, syncRunRedactedError, nil
	}
	return code, textcut.PrefixBytes(message, syncRunErrorMessageMax), nil
}

func syncRunMessageUnsafe(message string) bool {
	if syncRunCredentialMarkerPattern.MatchString(message) {
		return true
	}
	lower := strings.ToLower(message)
	for _, marker := range []string{
		"authorization", "bearer ", "basic ", "password", "passwd", "secret", "cookie",
		"begin:vcard", "http://", "https://", "href", "cursor", "request body",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func getSyncRun(
	ctx context.Context, q dbcore.Querier, condition string, args []any,
) (*SyncRun, error) {
	query := `SELECT ` + syncRunColumns + ` FROM carddav_sync_runs WHERE ` + condition + ` ORDER BY id DESC LIMIT 1`
	run, err := scanSyncRun(q.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // No matching CardDAV run is a valid empty status.
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

func scanSyncRun(sc dbcore.Scanner) (*SyncRun, error) {
	var run SyncRun
	var started sqliteutil.RequiredTimestamp
	var finished sqliteutil.NullableTimestamp
	var bindingConflicts sql.NullInt64
	if err := sc.Scan(&run.ID, &run.AccountID, &run.Trigger, &run.Full, &run.State, &started, &finished,
		&run.Books, &run.Created, &run.Updated, &run.Removed, &bindingConflicts, &run.ErrorCode, &run.ErrorMessage); err != nil {
		return nil, err
	}
	if bindingConflicts.Valid {
		value := bindingConflicts.Int64
		run.BindingConflicts = &value
	}
	run.StartedAt = started.Time.UTC()
	if finished.Valid {
		value := finished.Time.UTC()
		run.FinishedAt = &value
	}
	return &run, nil
}
