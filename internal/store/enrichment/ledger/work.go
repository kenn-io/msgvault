package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

var (
	ErrStaleLease                = errors.New("person enrichment lease is stale")
	ErrProviderCostBoundExceeded = errors.New("person enrichment provider cost exceeded guaranteed maximum")
)

type RunCounters struct {
	RequestsStarted       int64
	CostReservedUSDMicros int64
	CostChargedUSDMicros  int64
}

type AttemptCompletion struct {
	State             string
	ActualCost        personenrichment.Cost
	ActualCostMissing bool
	CostReconciled    bool
	FactGenerationKey string
	CompletedAt       time.Time
	RefreshAt         *time.Time
	RefreshGeneration string
}

// WorkConflictClause keeps the generation attached to the
// trigger kind selected by triggerFromMaskAndGeneration. Each publisher writes
// one trigger bit, so a generation replaces the stored value only when that
// incoming kind has at least the stored kind's priority.
const WorkConflictClause = `
	ON CONFLICT (person_id, profile_fingerprint) DO UPDATE SET
		trigger_mask = CASE
			WHEN (person_enrichment_work.lease_owner IS NOT NULL
			      OR person_enrichment_work.active_attempt_id IS NOT NULL)
			 AND NOT person_enrichment_work.has_fresh_trigger
			 AND (person_enrichment_work.trigger_mask <> excluded.trigger_mask
			      OR person_enrichment_work.trigger_generation <> excluded.trigger_generation)
			THEN excluded.trigger_mask
			ELSE person_enrichment_work.trigger_mask | excluded.trigger_mask
		END,
		trigger_generation = CASE
			WHEN (person_enrichment_work.lease_owner IS NOT NULL
			      OR person_enrichment_work.active_attempt_id IS NOT NULL)
			 AND NOT person_enrichment_work.has_fresh_trigger
			 AND (person_enrichment_work.trigger_mask <> excluded.trigger_mask
			      OR person_enrichment_work.trigger_generation <> excluded.trigger_generation)
			THEN excluded.trigger_generation
			WHEN excluded.trigger_mask = 16 THEN excluded.trigger_generation
			WHEN excluded.trigger_mask = 2
			 AND (person_enrichment_work.trigger_mask & 16) = 0 THEN excluded.trigger_generation
			WHEN excluded.trigger_mask = 4
			 AND (person_enrichment_work.trigger_mask & 18) = 0 THEN excluded.trigger_generation
			WHEN excluded.trigger_mask = 8
			 AND (person_enrichment_work.trigger_mask & 22) = 0 THEN excluded.trigger_generation
			WHEN excluded.trigger_mask = 1
			 AND (person_enrichment_work.trigger_mask & 30) = 0 THEN excluded.trigger_generation
			ELSE person_enrichment_work.trigger_generation
		END,
		has_fresh_trigger = CASE
			WHEN (person_enrichment_work.lease_owner IS NOT NULL
			      OR person_enrichment_work.active_attempt_id IS NOT NULL)
			 AND (person_enrichment_work.has_fresh_trigger
			      OR person_enrichment_work.trigger_mask <> excluded.trigger_mask
			      OR person_enrichment_work.trigger_generation <> excluded.trigger_generation)
			THEN TRUE
			ELSE person_enrichment_work.has_fresh_trigger
		END,
		due_at = CASE WHEN excluded.due_at < person_enrichment_work.due_at
		              THEN excluded.due_at ELSE person_enrichment_work.due_at END
	WHERE NOT EXISTS (
		SELECT 1 FROM person_enrichment_attempts consumed
		WHERE consumed.id = person_enrichment_work.active_attempt_id
		  AND consumed.trigger_generation = excluded.trigger_generation
		  AND consumed.trigger_kind = CASE excluded.trigger_mask
			WHEN 1 THEN 'tracked'
			WHEN 2 THEN 'identity'
			WHEN 4 THEN 'claim_expiry'
			WHEN 8 THEN 'refresh'
			WHEN 16 THEN 'manual'
		  END
	)`

func TriggerMask(kind personenrichment.TriggerKind) (int64, error) {
	switch kind {
	case personenrichment.TriggerTracked:
		return 1, nil
	case personenrichment.TriggerIdentity:
		return 2, nil
	case personenrichment.TriggerExpiry:
		return 4, nil
	case personenrichment.TriggerRefresh:
		return 8, nil
	case personenrichment.TriggerManual:
		return 16, nil
	default:
		return 0, fmt.Errorf("invalid person enrichment trigger kind %q", kind)
	}
}

func CompleteAttempt(
	ctx context.Context, tx dbcore.BoundTx, clock func() time.Time, token personenrichment.LeaseToken,
	completion AttemptCompletion,
) (bool, error) {
	if completion.State != StateSucceeded {
		return false, errors.New("successful person enrichment completion requires succeeded state")
	}
	if !completion.ActualCostMissing {
		if err := completion.ActualCost.Validate(); err != nil {
			return false, err
		}
	}
	if completion.FactGenerationKey != "" && !validPersonFactGenerationKey(completion.FactGenerationKey) {
		return false, errors.New("successful person enrichment completion has invalid fact generation key")
	}
	completionTime := completion.CompletedAt.UTC()
	if completion.CompletedAt.IsZero() {
		completionTime = clock()
	}
	if completion.RefreshAt != nil {
		if !completion.RefreshAt.After(completionTime) || strings.TrimSpace(completion.RefreshGeneration) == "" {
			return false, errors.New("person enrichment refresh completion is invalid")
		}
	}
	if err := VerifyLease(ctx, tx, token); err != nil {
		return false, err
	}
	costViolation := false
	if !completion.CostReconciled {
		var err error
		costViolation, err = ReconcileCost(ctx, tx, token.AttemptID,
			completion.ActualCost, completion.ActualCostMissing, completionTime)
		if err != nil {
			return false, err
		}
	}
	state := StateSucceeded
	var failureClass any
	if costViolation {
		state = "terminal"
		failureClass = string(personenrichment.FailureTerminal)
	}
	result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
		SET state = ?, failure_class = ?, completed_at = ?, fact_generation_key = ?, next_action_at = NULL,
		    lease_owner = NULL, lease_until = NULL
		WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?`,
		state, failureClass, completionTime, NullableTrimmed(completion.FactGenerationKey),
		token.AttemptID, token.RunID,
		token.Owner, token.Fence)
	if err != nil {
		return false, fmt.Errorf("complete person enrichment attempt: %w", err)
	}
	if err := RequireOneLeaseRow(result); err != nil {
		return false, err
	}
	if completion.RefreshAt == nil || costViolation {
		return costViolation, SettleTerminalWork(ctx, tx, token, nil)
	}
	refresh := TriggerInput{
		PersonID: token.WorkPersonID, ProfileFingerprint: token.ProfileFingerprint,
		Kind: personenrichment.TriggerRefresh, Generation: completion.RefreshGeneration,
		DueAt: completion.RefreshAt.UTC(),
	}
	return false, SettleTerminalWork(ctx, tx, token, &refresh)
}

func validPersonFactGenerationKey(value string) bool {
	digest, ok := strings.CutPrefix(value, "sha256:")
	return ok && dbcore.ValidLowerSHA256(digest)
}

func lockEnrichmentWorkTx(
	ctx context.Context, tx dbcore.BoundTx, token personenrichment.LeaseToken,
) (sql.NullInt64, error) {
	work, err := LockWorkState(ctx, tx, token)
	return work.ActiveID, err
}

type LockedWork struct {
	ActiveID        sql.NullInt64
	HasFreshTrigger bool
}

func LockWorkState(
	ctx context.Context, tx dbcore.BoundTx, token personenrichment.LeaseToken,
) (LockedWork, error) {
	var work LockedWork
	err := tx.QueryRowContext(ctx, `SELECT active_attempt_id, has_fresh_trigger
		FROM person_enrichment_work
		WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
		  AND lease_owner = ? AND lease_fence = ?`+tx.SelectForUpdate(),
		token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.Owner, token.Fence).Scan(
		&work.ActiveID, &work.HasFreshTrigger)
	if errors.Is(err, sql.ErrNoRows) {
		return work, ErrStaleLease
	}
	if err != nil {
		return work, fmt.Errorf("lock person enrichment work: %w", err)
	}
	if token.AttemptID != 0 && (!work.ActiveID.Valid || work.ActiveID.Int64 != token.AttemptID) {
		return work, ErrStaleLease
	}
	return work, nil
}

// LockWorkRowForOrdering takes the row lock on a work row by key
// without verifying any lease on it. It exists so a transaction that must lock
// the attempt row can first take the work row in the order every lease
// mutation uses (work, then attempt). A missing row is not an error: the caller
// is about to read the attempt and decide from that what the missing work row
// means.
func LockWorkRowForOrdering(
	ctx context.Context, tx dbcore.BoundTx, personID int64, fingerprint string,
) error {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM person_enrichment_work
		WHERE person_id = ? AND profile_fingerprint = ?`+tx.SelectForUpdate(),
		personID, fingerprint).Scan(&one)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("lock person enrichment work for ordering: %w", err)
	}
	return nil
}

func LockPerson(
	ctx context.Context, tx dbcore.BoundTx, personID int64,
) (int64, error) {
	lockClause := tx.SelectForUpdate()
	// SQLite has no SELECT FOR UPDATE. Make the person gate the transaction's
	// first write so its database-wide writer lock provides the same ordering
	// before this transaction reads work or attempts.
	if lockClause == "" {
		result, err := tx.ExecContext(ctx,
			`UPDATE persons SET revision = revision WHERE id = ?`, personID)
		if err != nil {
			return 0, fmt.Errorf("lock person enrichment person: %w", err)
		}
		if rows, err := result.RowsAffected(); err != nil {
			return 0, fmt.Errorf("count locked person enrichment person: %w", err)
		} else if rows != 1 {
			return 0, sql.ErrNoRows
		}
	} else {
		// PostgreSQL enrichment transactions only mutate non-key person fields.
		// A NO KEY UPDATE lock still serializes those transactions with each
		// other while remaining compatible with the KEY SHARE lock PostgreSQL
		// takes for sweep-work foreign-key publication.
		lockClause = " FOR NO KEY UPDATE"
	}
	var revision int64
	if err := tx.QueryRowContext(ctx, `SELECT revision FROM persons WHERE id = ?`+
		lockClause, personID).Scan(&revision); err != nil {
		return 0, fmt.Errorf("lock person enrichment person: %w", err)
	}
	return revision, nil
}

func VerifyLease(
	ctx context.Context, tx dbcore.BoundTx, token personenrichment.LeaseToken,
) error {
	activeID, err := lockEnrichmentWorkTx(ctx, tx, token)
	if err != nil {
		return err
	}
	if token.AttemptID == 0 && activeID.Valid {
		return ErrStaleLease
	}
	return nil
}

func RequireOneLeaseRow(result sql.Result) error {
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrStaleLease
	}
	return nil
}

func DeleteTerminalWork(
	ctx context.Context, tx dbcore.BoundTx, token personenrichment.LeaseToken,
) error {
	return SettleTerminalWork(ctx, tx, token, nil)
}

func SettleTerminalWork(
	ctx context.Context, tx dbcore.BoundTx, token personenrichment.LeaseToken,
	refresh *TriggerInput,
) error {
	var kind personenrichment.TriggerKind
	var generation string
	if err := tx.QueryRowContext(ctx, `SELECT trigger_kind, trigger_generation
		FROM person_enrichment_attempts WHERE id = ? AND run_id = ?`,
		token.AttemptID, token.RunID).Scan(&kind, &generation); err != nil {
		return fmt.Errorf("load terminal person enrichment trigger: %w", err)
	}
	mask, err := TriggerMask(kind)
	if err != nil {
		return err
	}
	if refresh == nil {
		result, err := tx.ExecContext(ctx, `DELETE FROM person_enrichment_work
			WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
			  AND active_attempt_id = ? AND lease_owner = ? AND lease_fence = ?
			  AND trigger_mask = ? AND trigger_generation = ? AND NOT has_fresh_trigger`,
			token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.AttemptID,
			token.Owner, token.Fence, mask, generation)
		if err != nil {
			return fmt.Errorf("delete terminal person enrichment work: %w", err)
		}
		if deleted, err := result.RowsAffected(); err != nil {
			return err
		} else if deleted == 1 {
			return nil
		}
	} else {
		refreshMask, err := TriggerMask(refresh.Kind)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
			SET trigger_mask = ?, trigger_generation = ?, due_at = ?,
			    run_id = NULL, active_attempt_id = NULL,
			    lease_owner = NULL, lease_until = NULL
			WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
			  AND active_attempt_id = ? AND lease_owner = ? AND lease_fence = ?
			  AND trigger_mask = ? AND trigger_generation = ? AND NOT has_fresh_trigger`,
			refreshMask, strings.TrimSpace(refresh.Generation), refresh.DueAt.UTC(),
			token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.AttemptID,
			token.Owner, token.Fence, mask, generation)
		if err != nil {
			return fmt.Errorf("replace completed person enrichment work with refresh: %w", err)
		}
		if replaced, err := result.RowsAffected(); err != nil {
			return err
		} else if replaced == 1 {
			return nil
		}
	}
	var hasFreshTrigger bool
	if err := tx.QueryRowContext(ctx, `SELECT has_fresh_trigger
		FROM person_enrichment_work
		WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
		  AND active_attempt_id = ? AND lease_owner = ? AND lease_fence = ?`,
		token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.AttemptID,
		token.Owner, token.Fence).Scan(&hasFreshTrigger); err != nil {
		return fmt.Errorf("load coalesced person enrichment work: %w", err)
	}
	if !hasFreshTrigger {
		return errors.New("person enrichment work changed without a fresh trigger")
	}
	result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
		SET run_id = NULL, active_attempt_id = NULL,
		    lease_owner = NULL, lease_until = NULL, has_fresh_trigger = FALSE
		WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
		  AND active_attempt_id = ? AND lease_owner = ? AND lease_fence = ?`,
		token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.AttemptID,
		token.Owner, token.Fence)
	if err != nil {
		return fmt.Errorf("retain coalesced person enrichment work: %w", err)
	}
	if err := RequireOneLeaseRow(result); err != nil {
		return err
	}
	if refresh != nil {
		if err := ValidateTrigger(*refresh); err != nil {
			return err
		}
		if err := PutWork(ctx, tx, *refresh); err != nil {
			return fmt.Errorf("publish person enrichment refresh work: %w", err)
		}
	}
	return nil
}

func NullableTrimmed(value string) any {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return value
}

func NullableOpaqueID(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func LockCounters(
	ctx context.Context, tx dbcore.BoundTx, runID, personID int64,
	fingerprint, day string,
) (RunCounters, RunCounters, RunCounters, error) {
	var run, person, daily RunCounters
	lock := tx.SelectForUpdate()
	if err := tx.QueryRowContext(ctx, `SELECT requests_started, cost_reserved_usd_micros,
		cost_charged_usd_micros FROM person_enrichment_run_counters WHERE run_id = ?`+lock,
		runID).Scan(&run.RequestsStarted, &run.CostReservedUSDMicros, &run.CostChargedUSDMicros); err != nil {
		return run, person, daily, fmt.Errorf("lock enrichment run counter: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT requests_started, cost_reserved_usd_micros,
		cost_charged_usd_micros FROM person_enrichment_person_day_counters
		WHERE person_id = ? AND profile_fingerprint = ? AND utc_day = ?`+lock,
		personID, fingerprint, day).Scan(&person.RequestsStarted,
		&person.CostReservedUSDMicros, &person.CostChargedUSDMicros); err != nil {
		return run, person, daily, fmt.Errorf("lock enrichment person-day counter: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT requests_started, cost_reserved_usd_micros,
		cost_charged_usd_micros FROM person_enrichment_day_counters
		WHERE profile_fingerprint = ? AND utc_day = ?`+lock,
		fingerprint, day).Scan(&daily.RequestsStarted,
		&daily.CostReservedUSDMicros, &daily.CostChargedUSDMicros); err != nil {
		return run, person, daily, fmt.Errorf("lock enrichment day counter: %w", err)
	}
	return run, person, daily, nil
}

// maxProviderChargeMicros is a million dollars for one request.
const maxProviderChargeMicros = 1_000_000 * 1_000_000

func ReconcileCost(
	ctx context.Context, tx dbcore.BoundTx, attemptID int64,
	actual personenrichment.Cost, missing bool, now time.Time,
) (bool, error) {
	var runID, personID, reserved int64
	var fingerprint string
	var hard bool
	var created sqliteutil.NullableTimestamp
	err := tx.QueryRowContext(ctx, `SELECT run_id, person_id, profile_fingerprint,
		created_at, hard_cost_cap_enforced, reserved_cost_usd_micros
		FROM person_enrichment_attempts WHERE id = ?`+tx.SelectForUpdate(), attemptID).Scan(
		&runID, &personID, &fingerprint, &created, &hard, &reserved)
	if err != nil {
		return false, fmt.Errorf("lock person enrichment attempt cost: %w", err)
	}
	if !created.Valid {
		return false, errors.New("person enrichment attempt has invalid creation day")
	}
	// The charge comes from the provider. The counters below add up many of
	// them, and one that overflows can no longer be read.
	actual.AmountMicros = min(actual.AmountMicros, maxProviderChargeMicros)
	charged := int64(0)
	actualValue := any(nil)
	violation := false
	if hard {
		charged = reserved
		if !missing {
			if err := actual.Validate(); err != nil {
				return false, err
			}
			if actual.Currency == "USD" && !actual.Estimated {
				actualValue = actual.AmountMicros
				if actual.AmountMicros <= reserved {
					charged = actual.AmountMicros
				} else {
					violation = true
					charged = actual.AmountMicros
					_, disableErr := tx.ExecContext(ctx, `INSERT INTO person_enrichment_profile_accounting
						(profile_fingerprint, starts_disabled, safe_error, disabled_at)
						VALUES (?, ?, 'provider actual charge exceeded guaranteed maximum', ?)
						ON CONFLICT (profile_fingerprint) DO UPDATE SET starts_disabled = excluded.starts_disabled,
							safe_error = excluded.safe_error, disabled_at = excluded.disabled_at`,
						fingerprint, true, now)
					if disableErr != nil {
						return false, fmt.Errorf("disable enrichment starts after accounting violation: %w", disableErr)
					}
				}
			}
		}
	} else if !missing && actual.Currency == "USD" {
		charged = actual.AmountMicros
		actualValue = actual.AmountMicros
	}
	day := created.Time.UTC().Format("2006-01-02")
	if _, _, _, err := LockCounters(ctx, tx, runID, personID, fingerprint, day); err != nil {
		return false, err
	}
	updates := []struct {
		query string
		args  []any
	}{
		{`UPDATE person_enrichment_run_counters SET cost_reserved_usd_micros = cost_reserved_usd_micros - ?,
			cost_charged_usd_micros = cost_charged_usd_micros + ? WHERE run_id = ?`, []any{reserved, charged, runID}},
		{`UPDATE person_enrichment_person_day_counters SET cost_reserved_usd_micros = cost_reserved_usd_micros - ?,
			cost_charged_usd_micros = cost_charged_usd_micros + ?
			WHERE person_id = ? AND profile_fingerprint = ? AND utc_day = ?`, []any{reserved, charged, personID, fingerprint, day}},
		{`UPDATE person_enrichment_day_counters SET cost_reserved_usd_micros = cost_reserved_usd_micros - ?,
			cost_charged_usd_micros = cost_charged_usd_micros + ?
			WHERE profile_fingerprint = ? AND utc_day = ?`, []any{reserved, charged, fingerprint, day}},
	}
	for _, update := range updates {
		if _, err := tx.ExecContext(ctx, update.query, update.args...); err != nil {
			return false, fmt.Errorf("reconcile person enrichment cost: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
		SET reserved_cost_usd_micros = 0, actual_cost_usd_micros = ? WHERE id = ?`,
		actualValue, attemptID); err != nil {
		return false, fmt.Errorf("record person enrichment actual cost: %w", err)
	}
	return violation, nil
}

const StateSucceeded = "succeeded"
