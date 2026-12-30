// Package ledger shares sweep accounting and locks between workers and archive publication.
package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

const (
	BatchRunning   = "running"
	BatchFailed    = "failed"
	BatchCancelled = "cancelled"
)

type Attempt struct {
	RunID               string
	PersonID            int64
	LeaseFence          int64
	ProviderFingerprint string
	Status              peoplesweep.AttemptStatus
	FailureClass        peoplesweep.FailureClass
	leaseCurrent        bool
}

func LockAttempt(
	ctx context.Context, tx dbcore.BoundTx, attemptID string,
) (Attempt, error) {
	if !tx.Postgres {
		if _, err := tx.ExecContext(ctx,
			`UPDATE person_sweep_attempts SET id = id WHERE id = ?`, attemptID); err != nil {
			return Attempt{}, fmt.Errorf("lock person sweep attempt: %w", err)
		}
	}
	query := `SELECT run_id, person_id, lease_fence, provider_fingerprint, status, failure_class
	          FROM person_sweep_attempts WHERE id = ?`
	if tx.Postgres {
		query += " FOR UPDATE"
	}
	var attempt Attempt
	if err := tx.QueryRowContext(ctx, query, attemptID).Scan(&attempt.RunID,
		&attempt.PersonID, &attempt.LeaseFence, &attempt.ProviderFingerprint,
		&attempt.Status, &attempt.FailureClass); err != nil {
		return Attempt{}, fmt.Errorf("load person sweep attempt: %w", err)
	}
	return attempt, nil
}

func LockRun(ctx context.Context, tx dbcore.BoundTx, runID string) error {
	if !tx.Postgres {
		_, err := tx.ExecContext(ctx, `UPDATE person_sweep_runs SET id = id WHERE id = ?`, runID)
		return err
	}
	var locked string
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM person_sweep_runs WHERE id = ? FOR UPDATE`, runID).Scan(&locked); err != nil {
		return fmt.Errorf("lock person sweep run: %w", err)
	}
	return nil
}

func RequireRunningRun(
	ctx context.Context, tx dbcore.BoundTx, runID string,
) error {
	if err := LockRun(ctx, tx, runID); err != nil {
		return err
	}
	var status peoplesweep.RunStatus
	if err := tx.QueryRowContext(ctx,
		`SELECT status FROM person_sweep_runs WHERE id = ?`, runID).Scan(&status); err != nil {
		return fmt.Errorf("load person sweep run status: %w", err)
	}
	if status != peoplesweep.RunRunning {
		return errors.New("person sweep run is terminal")
	}
	return nil
}

func BudgetUsage(
	ctx context.Context, tx dbcore.BoundTx, query string, args ...any,
) (peoplesweep.Usage, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return peoplesweep.Usage{}, err
	}
	defer func() { _ = rows.Close() }()
	var total peoplesweep.Usage
	for rows.Next() {
		var status string
		var reserved, actual peoplesweep.Usage
		if err := rows.Scan(&status, &reserved.Requests, &reserved.InputTokens,
			&reserved.OutputTokens, &reserved.EstimatedCostMicroUSD, &actual.Requests,
			&actual.InputTokens, &actual.OutputTokens, &actual.EstimatedCostMicroUSD); err != nil {
			return peoplesweep.Usage{}, err
		}
		if status == "reserved" || status == BatchRunning {
			actual = reserved
		}
		var addErr error
		total, addErr = total.Add(actual)
		if addErr != nil {
			return peoplesweep.Usage{}, addErr
		}
	}
	return total, rows.Err()
}

func LockDailyUsage(
	ctx context.Context, tx dbcore.BoundTx, day string,
) (peoplesweep.DailyUsage, error) {
	query := `SELECT reserved_requests, reserved_input_tokens, reserved_output_tokens,
	                 reserved_cost_micro_usd, actual_requests, actual_input_tokens,
	                 actual_output_tokens, actual_cost_micro_usd
	          FROM person_sweep_daily_usage WHERE utc_day = ?`
	if tx.Postgres {
		query += " FOR UPDATE"
	}
	var usage peoplesweep.DailyUsage
	err := tx.QueryRowContext(ctx, query, day).Scan(&usage.Reserved.Requests,
		&usage.Reserved.InputTokens, &usage.Reserved.OutputTokens,
		&usage.Reserved.EstimatedCostMicroUSD, &usage.Actual.Requests,
		&usage.Actual.InputTokens, &usage.Actual.OutputTokens,
		&usage.Actual.EstimatedCostMicroUSD)
	if err != nil {
		return peoplesweep.DailyUsage{}, fmt.Errorf("lock person sweep daily usage: %w", err)
	}
	return usage, nil
}

// RepairPurpose names the only repair purpose that may share a batch
// ordinal with the given lead call. An unknown lead purpose has no partner.
func RepairPurpose(leadPurpose string) (string, bool) {
	switch leadPurpose {
	case peoplesweep.ProviderCallPurposePrimary:
		return peoplesweep.ProviderCallPurposeRepair, true
	case peoplesweep.ProviderCallPurposeBrief:
		return peoplesweep.ProviderCallPurposeBriefRepair, true
	default:
		return "", false
	}
}

type Batch struct {
	Day               string
	Purpose           string
	ReservationID     string
	BudgetFingerprint string
	InputHash         string
	ItemCount         int
	Status            string
	Reserved          peoplesweep.Usage
	Actual            peoplesweep.Usage
	RequestID         string
	LatencyMS         int64
	Completed         sqliteutil.NullableTimestamp
}

func LoadBatch(ctx context.Context, tx dbcore.BoundTx, attemptID string,
	ordinal, callOrdinal int, forUpdate bool,
) (Batch, bool, error) {
	query := `SELECT utc_day, purpose, reservation_id, budget_fingerprint, input_hash,
	                 item_count, status, reserved_requests,
	                 reserved_input_tokens, reserved_output_tokens, reserved_cost_micro_usd,
	                 actual_requests, actual_input_tokens, actual_output_tokens,
	                 actual_cost_micro_usd, provider_request_id, latency_milliseconds,
	                 completed_at
	          FROM person_sweep_batches
	          WHERE attempt_id = ? AND batch_ordinal = ? AND call_ordinal = ?`
	if forUpdate {
		query += " FOR UPDATE"
	}
	var batch Batch
	err := tx.QueryRowContext(ctx, query, attemptID, ordinal, callOrdinal).Scan(&batch.Day,
		&batch.Purpose, &batch.ReservationID, &batch.BudgetFingerprint, &batch.InputHash,
		&batch.ItemCount, &batch.Status, &batch.Reserved.Requests,
		&batch.Reserved.InputTokens, &batch.Reserved.OutputTokens,
		&batch.Reserved.EstimatedCostMicroUSD, &batch.Actual.Requests,
		&batch.Actual.InputTokens, &batch.Actual.OutputTokens,
		&batch.Actual.EstimatedCostMicroUSD, &batch.RequestID, &batch.LatencyMS,
		&batch.Completed)
	if errors.Is(err, sql.ErrNoRows) {
		return Batch{}, false, nil
	}
	if err != nil {
		return Batch{}, false, fmt.Errorf("load person sweep batch: %w", err)
	}
	return batch, true, nil
}

func (batch Batch) Matches(input peoplesweep.BudgetReservationRequest) bool {
	return batch.Day == input.UTCDate &&
		batch.Purpose == input.Purpose &&
		batch.ReservationID == input.ReservationID() &&
		batch.BudgetFingerprint == input.Budget.Fingerprint() &&
		batch.InputHash == input.InputHash &&
		batch.ItemCount == input.ItemCount && batch.Reserved == (peoplesweep.Usage{
		Requests: input.EstimatedRequests, InputTokens: input.EstimatedInputTokens,
		OutputTokens:          input.EstimatedOutputTokens,
		EstimatedCostMicroUSD: input.EstimatedCostMicroUSD})
}

func AdjustDailyUsage(ctx context.Context, tx dbcore.BoundTx, day string,
	reservedDelta, actualDelta peoplesweep.Usage,
) error {
	result, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE person_sweep_daily_usage
		SET reserved_requests = reserved_requests + ?,
		    reserved_input_tokens = reserved_input_tokens + ?,
		    reserved_output_tokens = reserved_output_tokens + ?,
		    reserved_cost_micro_usd = reserved_cost_micro_usd + ?,
		    actual_requests = actual_requests + ?,
		    actual_input_tokens = actual_input_tokens + ?,
		    actual_output_tokens = actual_output_tokens + ?,
		    actual_cost_micro_usd = actual_cost_micro_usd + ?, updated_at = %s
		WHERE utc_day = ?`, tx.Now()), reservedDelta.Requests,
		reservedDelta.InputTokens, reservedDelta.OutputTokens,
		reservedDelta.EstimatedCostMicroUSD, actualDelta.Requests,
		actualDelta.InputTokens, actualDelta.OutputTokens,
		actualDelta.EstimatedCostMicroUSD, day)
	if err != nil {
		return fmt.Errorf("adjust person sweep daily usage: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil || changed != 1 {
		return errors.New("adjust person sweep daily usage: daily row is missing")
	}
	return nil
}

type Coordinate struct {
	Ordinal     int
	CallOrdinal int
	Purpose     string
	Day         string
}

func (coordinate Coordinate) ProviderCoordinate() peoplesweep.ProviderCallCoordinate {
	return peoplesweep.ProviderCallCoordinate{BatchOrdinal: coordinate.Ordinal,
		CallOrdinal: coordinate.CallOrdinal, Purpose: coordinate.Purpose}
}

func LoadCoordinate(
	ctx context.Context, tx dbcore.BoundTx, attemptID string, ordinal, callOrdinal int,
) (Coordinate, bool, error) {
	coordinate := Coordinate{Ordinal: ordinal, CallOrdinal: callOrdinal}
	err := tx.QueryRowContext(ctx, `SELECT purpose, utc_day FROM person_sweep_batches
		WHERE attempt_id = ? AND batch_ordinal = ? AND call_ordinal = ?`,
		attemptID, ordinal, callOrdinal).Scan(&coordinate.Purpose, &coordinate.Day)
	if errors.Is(err, sql.ErrNoRows) {
		return Coordinate{}, false, nil
	}
	if err != nil {
		return Coordinate{}, false,
			fmt.Errorf("load person sweep batch coordinate: %w", err)
	}
	return coordinate, true, nil
}

func ListCoordinates(
	ctx context.Context, tx dbcore.BoundTx, attemptID string,
) ([]Coordinate, error) {
	rows, err := tx.QueryContext(ctx, `SELECT batch_ordinal, call_ordinal, purpose, utc_day
		FROM person_sweep_batches WHERE attempt_id = ?
		ORDER BY batch_ordinal, call_ordinal`, attemptID)
	if err != nil {
		return nil, fmt.Errorf("list person sweep batch coordinates: %w", err)
	}
	defer func() { _ = rows.Close() }()
	coordinates := make([]Coordinate, 0)
	for rows.Next() {
		var coordinate Coordinate
		if err := rows.Scan(&coordinate.Ordinal, &coordinate.CallOrdinal,
			&coordinate.Purpose, &coordinate.Day); err != nil {
			return nil, fmt.Errorf("scan person sweep batch coordinate: %w", err)
		}
		coordinates = append(coordinates, coordinate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person sweep batch coordinates: %w", err)
	}
	return coordinates, nil
}

// ValidateCoordinates accepts a contiguous run of extraction
// batches, each a primary call with at most one repair on the same ordinal,
// optionally closed by one brief batch with at most one brief_repair. The brief
// ordinal is therefore greater than every extraction ordinal in the attempt.
func ValidateCoordinates(coordinates []Coordinate) error {
	expectedBatch := 0
	briefSeen := false
	for index := 0; index < len(coordinates); {
		lead := coordinates[index]
		repairPurpose, known := RepairPurpose(lead.Purpose)
		if lead.Ordinal != expectedBatch || lead.CallOrdinal != 0 || !known ||
			(briefSeen && lead.Purpose != peoplesweep.ProviderCallPurposeBrief) {
			return errors.New("provider calls contain a gap or missing primary")
		}
		if lead.Purpose == peoplesweep.ProviderCallPurposeBrief {
			if briefSeen {
				return errors.New("provider calls contain more than one brief")
			}
			briefSeen = true
		}
		index++
		if index < len(coordinates) && coordinates[index].Ordinal == expectedBatch {
			repair := coordinates[index]
			if repair.CallOrdinal != 1 || repair.Purpose != repairPurpose {
				return errors.New("provider calls contain a duplicate or mismatched repair")
			}
			index++
			if index < len(coordinates) && coordinates[index].Ordinal == expectedBatch {
				return errors.New("provider calls contain more than one repair")
			}
		}
		expectedBatch++
	}
	return nil
}

func ValidFailureClass(class peoplesweep.FailureClass) bool {
	return class == peoplesweep.FailurePolicy || class == peoplesweep.FailureBudget ||
		class == peoplesweep.FailureLeaseLost || class == peoplesweep.FailureRateLimited ||
		class == peoplesweep.FailureTimeout || class == peoplesweep.FailureProviderHTTP ||
		class == peoplesweep.FailureInvalidOutput || class == peoplesweep.FailureArchiveGap ||
		class == peoplesweep.FailureInternal
}

func RefreshUsage(
	ctx context.Context, tx dbcore.BoundTx, attemptID, runID string,
) error {
	// Commitment calls belong to the run but have no attempt. Apply only the
	// change in this locked attempt so a later refresh keeps those charges.
	var before, after peoplesweep.Usage
	if err := tx.QueryRowContext(ctx, `SELECT request_count, input_tokens, output_tokens, estimated_cost_micro_usd
		FROM person_sweep_attempts WHERE id = ?`, attemptID).Scan(&before.Requests, &before.InputTokens,
		&before.OutputTokens, &before.EstimatedCostMicroUSD); err != nil {
		return fmt.Errorf("load person sweep attempt usage: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `UPDATE person_sweep_attempts SET
		request_count = COALESCE((SELECT SUM(actual_requests) FROM person_sweep_batches WHERE attempt_id = ?), 0),
		input_tokens = COALESCE((SELECT SUM(actual_input_tokens) FROM person_sweep_batches WHERE attempt_id = ?), 0),
		output_tokens = COALESCE((SELECT SUM(actual_output_tokens) FROM person_sweep_batches WHERE attempt_id = ?), 0),
		estimated_cost_micro_usd = COALESCE((SELECT SUM(actual_cost_micro_usd) FROM person_sweep_batches WHERE attempt_id = ?), 0),
		latency_milliseconds = COALESCE((SELECT SUM(latency_milliseconds) FROM person_sweep_batches WHERE attempt_id = ?), 0),
		provider_request_id = COALESCE((SELECT provider_request_id FROM person_sweep_batches
			WHERE attempt_id = ? AND provider_request_id <> ''
			ORDER BY batch_ordinal DESC, call_ordinal DESC LIMIT 1), '')
		WHERE id = ? RETURNING request_count, input_tokens, output_tokens, estimated_cost_micro_usd`,
		attemptID, attemptID, attemptID, attemptID, attemptID, attemptID, attemptID).Scan(
		&after.Requests, &after.InputTokens, &after.OutputTokens, &after.EstimatedCostMicroUSD); err != nil {
		return fmt.Errorf("refresh person sweep attempt usage: %w", err)
	}
	_, err := tx.ExecContext(ctx, `UPDATE person_sweep_runs SET
		attempt_count = (SELECT COUNT(*) FROM person_sweep_attempts WHERE run_id = ?),
		success_count = (SELECT COUNT(*) FROM person_sweep_attempts WHERE run_id = ? AND status = 'succeeded'),
		failure_count = (SELECT COUNT(*) FROM person_sweep_attempts WHERE run_id = ? AND status = 'failed'),
		projected_write_count = COALESCE((SELECT SUM(projected_write_count) FROM person_sweep_attempts WHERE run_id = ?), 0),
		actual_requests = actual_requests + ?,
		actual_input_tokens = actual_input_tokens + ?,
		actual_output_tokens = actual_output_tokens + ?,
		actual_cost_micro_usd = actual_cost_micro_usd + ?
		WHERE id = ?`, runID, runID, runID, runID, after.Requests-before.Requests,
		after.InputTokens-before.InputTokens, after.OutputTokens-before.OutputTokens,
		after.EstimatedCostMicroUSD-before.EstimatedCostMicroUSD, runID)
	if err != nil {
		return fmt.Errorf("refresh person sweep run usage: %w", err)
	}
	return nil
}
