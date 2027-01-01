package enrichment

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/store/providerconsent"
)

var (
	ErrActiveAttemptConflict = errors.New("person enrichment work already has a different active attempt")
	ErrRequestHashConflict   = errors.New("person enrichment request hash belongs to different work")
)

var _ personenrichment.WorkStore = (*Store)(nil)

type PersonEnrichmentWorkInput struct {
	PersonID           int64
	ProfileFingerprint string
	Trigger            personenrichment.Trigger
	DueAt              time.Time
}

type PersonEnrichmentWork struct {
	PersonID           int64      `json:"person_id"`
	ProfileFingerprint string     `json:"profile_fingerprint"`
	TriggerMask        int64      `json:"trigger_mask"`
	TriggerGeneration  string     `json:"trigger_generation"`
	DueAt              time.Time  `json:"due_at"`
	LeaseOwner         *string    `json:"lease_owner,omitzero" nullable:"false"`
	LeaseFence         int64      `json:"lease_fence"`
	LeaseUntil         *time.Time `json:"lease_until,omitempty"`
	RunID              *int64     `json:"run_id,omitzero" nullable:"false"`
	ActiveAttemptID    *int64     `json:"active_attempt_id,omitzero" nullable:"false"`
	HasFreshTrigger    bool       `json:"has_fresh_trigger"`
}

type PersonEnrichmentWorkFilter struct {
	PersonID           int64
	ProfileFingerprint string
	DueBefore          *time.Time
	Limit              int
}

type PersonEnrichmentAttempt struct {
	ID                    int64      `json:"id"`
	RunID                 int64      `json:"run_id"`
	PersonID              int64      `json:"person_id"`
	ProfileFingerprint    string     `json:"profile_fingerprint"`
	TriggerKind           string     `json:"trigger_kind"`
	TriggerGeneration     string     `json:"trigger_generation"`
	PersonRevision        int64      `json:"person_revision"`
	PayloadHash           string     `json:"payload_hash"`
	RequestHash           string     `json:"request_hash"`
	State                 string     `json:"state"`
	ProviderRequestID     *string    `json:"provider_request_id,omitzero" nullable:"false"`
	ProviderJobID         *string    `json:"provider_job_id,omitzero" nullable:"false"`
	AdapterVersion        *string    `json:"adapter_version,omitzero" nullable:"false"`
	SchemaVersion         *string    `json:"schema_version,omitzero" nullable:"false"`
	GeneratedSchema       bool       `json:"generated_schema"`
	GeneratedSchemaHash   *string    `json:"generated_schema_hash,omitzero" nullable:"false"`
	ProgramFingerprint    *string    `json:"program_fingerprint,omitzero" nullable:"false"`
	FactGenerationKey     *string    `json:"fact_generation_key,omitzero" nullable:"false"`
	LeaseOwner            *string    `json:"lease_owner,omitzero" nullable:"false"`
	LeaseFence            int64      `json:"lease_fence"`
	LeaseUntil            *time.Time `json:"lease_until,omitempty"`
	NextActionAt          *time.Time `json:"next_action_at,omitempty"`
	AttemptCount          int64      `json:"attempt_count"`
	HardCostCapEnforced   bool       `json:"hard_cost_cap_enforced"`
	ReservedCostUSDMicros int64      `json:"reserved_cost_usd_micros"`
	ActualCostUSDMicros   *int64     `json:"actual_cost_usd_micros,omitzero" nullable:"false"`
	FailureClass          *string    `json:"failure_class,omitzero" nullable:"false"`
	CreatedAt             time.Time  `json:"created_at"`
	ProviderStartedAt     *time.Time `json:"provider_started_at,omitempty"`
	CompletedAt           *time.Time `json:"completed_at,omitempty"`
}

type PersonEnrichmentAttemptFilter struct {
	PersonID           int64
	ProfileFingerprint string
	State              string
	RunID              int64
	BeforeID           int64
	Limit              int
}

type personEnrichmentBudgetPolicy struct {
	RefreshInterval                 int64 `json:"refresh_interval"`
	MaxRequestsPerRun               int64 `json:"max_requests_per_run"`
	MaxRequestsPerDay               int64 `json:"max_requests_per_day"`
	MaxCostUSDMicrosPerPersonPerDay int64 `json:"max_cost_usd_micros_per_person_per_day"`
	MaxCostUSDMicrosPerRun          int64 `json:"max_cost_usd_micros_per_run"`
	MaxCostUSDMicrosPerDay          int64 `json:"max_cost_usd_micros_per_day"`
}

func (s *Store) PutPersonEnrichmentWorkContext(
	ctx context.Context, input PersonEnrichmentWorkInput,
) error {
	mask, err := ledger.TriggerMask(input.Trigger.Kind)
	if err != nil {
		return err
	}
	if input.PersonID <= 0 || !dbcore.ValidLowerSHA256(input.ProfileFingerprint) ||
		strings.TrimSpace(input.Trigger.Generation) == "" || input.DueAt.IsZero() {
		return errors.New("person enrichment work input is invalid")
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO person_enrichment_work
			(person_id, profile_fingerprint, trigger_mask, trigger_generation, due_at)
		VALUES (?, ?, ?, ?, ?)`+ledger.WorkConflictClause,
		input.PersonID, input.ProfileFingerprint, mask,
		strings.TrimSpace(input.Trigger.Generation), input.DueAt.UTC())
	if err != nil {
		return fmt.Errorf("put person enrichment work: %w", err)
	}
	return nil
}

// CancelPersonEnrichmentWorkOutsideProfilesContext terminalizes active
// attempts for unavailable profiles, retaining queued work until that exact
// profile is configured again. Claims select only configured fingerprints.
func (s *Store) CancelPersonEnrichmentWorkOutsideProfilesContext(
	ctx context.Context, activeFingerprints []string,
) error {
	seen := make(map[string]struct{}, len(activeFingerprints))
	arguments := make([]any, 0, len(activeFingerprints))
	for _, fingerprint := range activeFingerprints {
		if !dbcore.ValidLowerSHA256(fingerprint) {
			return errors.New("active person enrichment profile fingerprint is invalid")
		}
		if _, duplicate := seen[fingerprint]; duplicate {
			continue
		}
		seen[fingerprint] = struct{}{}
		arguments = append(arguments, fingerprint)
	}
	query := `SELECT person_id, profile_fingerprint, active_attempt_id
		FROM person_enrichment_work`
	if len(arguments) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(arguments)), ",")
		query += ` WHERE profile_fingerprint NOT IN (` + placeholders + `)`
	}
	type staleWork struct {
		personID      int64
		fingerprint   string
		activeAttempt sql.NullInt64
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, query+tx.SelectForUpdate(), arguments...)
		if err != nil {
			return fmt.Errorf("list unavailable person enrichment work: %w", err)
		}
		stale := make([]staleWork, 0)
		for rows.Next() {
			var item staleWork
			if err := rows.Scan(&item.personID, &item.fingerprint, &item.activeAttempt); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan unavailable person enrichment work: %w", err)
			}
			stale = append(stale, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate unavailable person enrichment work: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close unavailable person enrichment work: %w", err)
		}

		completedAt := s.runtime.Now()
		for _, item := range stale {
			if item.activeAttempt.Valid {
				if err := ledger.RejectDispatchInProgress(ctx, tx, s.runtime.Now, item.personID, item.fingerprint); err != nil {
					return err
				}
				if _, err := ledger.ReconcileCost(ctx, tx,
					item.activeAttempt.Int64, personenrichment.Cost{}, true, completedAt); err != nil {
					return err
				}
				result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
					SET state = 'terminal', failure_class = ?, completed_at = ?, next_action_at = NULL,
					    lease_owner = NULL, lease_until = NULL
					WHERE id = ? AND state IN ('queued','starting','pending','retry_wait','uncertain_start')`,
					personenrichment.FailureProfileUnavailable, completedAt, item.activeAttempt.Int64)
				if err != nil {
					return fmt.Errorf("terminalize unavailable person enrichment attempt: %w", err)
				}
				if err := ledger.RequireOneLeaseRow(result); err != nil {
					return err
				}
			}
			result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
				SET trigger_mask = CASE WHEN active_attempt_id IS NOT NULL AND NOT has_fresh_trigger
				        THEN 1 ELSE trigger_mask END,
				    trigger_generation = CASE WHEN active_attempt_id IS NOT NULL AND NOT has_fresh_trigger
				        THEN 'profile:' || CAST(active_attempt_id AS TEXT) ELSE trigger_generation END,
				    due_at = CASE WHEN active_attempt_id IS NOT NULL AND NOT has_fresh_trigger
				        THEN ? ELSE due_at END,
				    lease_owner = NULL, lease_until = NULL, run_id = NULL,
				    active_attempt_id = NULL, has_fresh_trigger = FALSE
				WHERE person_id = ? AND profile_fingerprint = ?`, completedAt, item.personID, item.fingerprint)
			if err != nil {
				return fmt.Errorf("retain unavailable person enrichment work: %w", err)
			}
			if err := ledger.RequireOneLeaseRow(result); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) ClaimWork(
	ctx context.Context, options personenrichment.ClaimOptions,
) (*personenrichment.WorkLease, error) {
	options.Owner = strings.TrimSpace(options.Owner)
	options.ProviderName = strings.TrimSpace(options.ProviderName)
	if options.RunID <= 0 || options.Owner == "" || options.ProviderName == "" ||
		!dbcore.ValidLowerSHA256(options.ProfileFingerprint) || options.Now.IsZero() || options.LeaseDuration <= 0 {
		return nil, errors.New("person enrichment claim options are invalid")
	}
	options.Now = options.Now.UTC()
	var lease *personenrichment.WorkLease
	err := s.owner.RetryContended(ctx, "claim person enrichment work", func() error {
		var err error
		lease, err = s.claimWorkOnce(ctx, options)
		return err
	})
	if err != nil {
		return nil, err
	}
	return lease, nil
}

func (s *Store) claimWorkOnce(
	ctx context.Context, options personenrichment.ClaimOptions,
) (*personenrichment.WorkLease, error) {
	leaseUntil := options.Now.Add(options.LeaseDuration)
	var lease *personenrichment.WorkLease
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		var runState, runKind string
		if err := tx.QueryRowContext(ctx, `SELECT state, kind FROM person_enrichment_runs WHERE id = ?`+
			tx.SelectForUpdate(), options.RunID).Scan(&runState, &runKind); err != nil {
			return fmt.Errorf("lock person enrichment run for claim: %w", err)
		}
		if s.runtime.Hooks.Run != nil {
			s.runtime.Hooks.Run("claim_run_locked")
		}
		if runState != personEnrichmentStateRunning {
			return errors.New("person enrichment claim requires a running run")
		}
		lock := ""
		if s.db.IsPostgreSQL() {
			lock = " FOR UPDATE OF w SKIP LOCKED"
		}
		query := `WITH candidate AS (
			SELECT w.person_id, w.profile_fingerprint
			FROM person_enrichment_work w
			JOIN person_enrichment_profiles p ON p.fingerprint = w.profile_fingerprint
			WHERE p.provider_name = ? AND w.profile_fingerprint = ?
			  AND (w.run_id = ? OR (? AND w.run_id IS NULL))
			  AND (NOT ? OR EXISTS (SELECT 1 FROM person_enrichment_attempts a WHERE a.id = w.active_attempt_id AND a.provider_job_id IS NOT NULL))
			  AND w.due_at <= ? AND (w.lease_owner IS NULL OR w.lease_until <= ?)
			ORDER BY CASE WHEN w.run_id = ? THEN 0 ELSE 1 END, w.due_at, w.person_id
			LIMIT 1` + lock + `
		)
		UPDATE person_enrichment_work
		SET run_id = COALESCE(run_id, ?), lease_owner = ?,
		    lease_fence = lease_fence + 1, lease_until = ?
		WHERE EXISTS (
			SELECT 1 FROM candidate c
			WHERE c.person_id = person_enrichment_work.person_id
			  AND c.profile_fingerprint = person_enrichment_work.profile_fingerprint)
		RETURNING person_id, profile_fingerprint, trigger_mask, trigger_generation,
		          run_id, active_attempt_id, lease_fence, lease_until`
		var (
			personID, triggerMask, runID, fence int64
			fingerprint, generation             string
			activeID                            sql.NullInt64
			until                               sqliteutil.NullableTimestamp
		)
		err := tx.QueryRowContext(ctx, query,
			options.ProviderName, options.ProfileFingerprint, options.RunID, runKind != "manual", options.Paused, options.Now, options.Now, options.RunID,
			options.RunID, options.Owner, leaseUntil).Scan(
			&personID, &fingerprint, &triggerMask, &generation, &runID, &activeID, &fence, &until)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim person enrichment work: %w", err)
		}
		if !until.Valid {
			return errors.New("claimed person enrichment work has invalid lease_until")
		}
		trigger, err := triggerFromMaskAndGeneration(triggerMask, generation)
		if err != nil {
			return err
		}
		token := personenrichment.LeaseToken{
			RunID: runID, WorkPersonID: personID, ProfileFingerprint: fingerprint,
			Owner: options.Owner, Fence: fence,
		}
		var active *personenrichment.DurableAttempt
		if activeID.Valid {
			token.AttemptID = activeID.Int64
			if _, err := tx.ExecContext(ctx, `
				UPDATE person_enrichment_attempts
				SET state = CASE
				        WHEN state = 'starting' THEN 'uncertain_start'
				        WHEN state = 'retry_wait' AND provider_job_id IS NOT NULL THEN 'pending'
				        ELSE state
				    END,
				    next_action_at = CASE
				        WHEN state = 'retry_wait' AND provider_job_id IS NOT NULL THEN NULL
				        ELSE next_action_at
				    END,
				    dispatch_authorized_at = CASE
				        WHEN state = 'pending' THEN NULL
				        ELSE dispatch_authorized_at
				    END,
				    lease_owner = ?, lease_fence = ?, lease_until = ?
				WHERE id = ? AND run_id = ?`, options.Owner, fence, leaseUntil,
				activeID.Int64, runID); err != nil {
				return fmt.Errorf("reclaim person enrichment active attempt: %w", err)
			}
			active, err = loadDurableAttemptTx(ctx, tx, token)
			if err != nil {
				return err
			}
		}
		lease = &personenrichment.WorkLease{
			Token: token, ProviderName: options.ProviderName, ProfileFingerprint: fingerprint,
			PersonID: personID, RunID: runID, ActiveAttempt: active, Trigger: trigger,
			LeaseUntil: until.Time,
		}
		return nil
	})
	return lease, err
}

func triggerFromMaskAndGeneration(mask int64, generation string) (personenrichment.Trigger, error) {
	// A coalesced row carries several trigger bits but one latest generation.
	// Prefer the most specific latest cause for request hashing.
	var kind personenrichment.TriggerKind
	switch {
	case mask&16 != 0:
		kind = personenrichment.TriggerManual
	case mask&2 != 0:
		kind = personenrichment.TriggerIdentity
	case mask&4 != 0:
		kind = personenrichment.TriggerExpiry
	case mask&8 != 0:
		kind = personenrichment.TriggerRefresh
	case mask&1 != 0:
		kind = personenrichment.TriggerTracked
	default:
		return personenrichment.Trigger{}, errors.New("person enrichment work has invalid trigger mask")
	}
	return personenrichment.Trigger{Kind: kind, Generation: generation}, nil
}

func (s *Store) RenewLease(
	ctx context.Context, token personenrichment.LeaseToken, until time.Time,
) error {
	if until.IsZero() || !until.After(s.runtime.Now()) {
		return errors.New("person enrichment lease renewal must be in the future")
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := updateEnrichmentWorkLeaseTx(ctx, tx, token, `lease_until = ?`, until.UTC()); err != nil {
			return err
		}
		if token.AttemptID > 0 {
			result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
				SET lease_until = ? WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?`,
				until.UTC(), token.AttemptID, token.RunID, token.Owner, token.Fence)
			if err != nil {
				return fmt.Errorf("renew person enrichment attempt lease: %w", err)
			}
			if err := ledger.RequireOneLeaseRow(result); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) ReleaseWork(
	ctx context.Context, token personenrichment.LeaseToken, release personenrichment.WorkRelease,
) error {
	if release.Outcome != "missing_identity" && release.Outcome != "policy" && release.Outcome != "suppressed" &&
		release.Outcome != "retry" && release.Outcome != "complete" {
		return fmt.Errorf("invalid person enrichment work release outcome %q", release.Outcome)
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if release.Outcome == "retry" {
			if err := ledger.LockAuthority(ctx, tx); err != nil {
				return err
			}
			if _, err := ledger.LockPerson(ctx, tx, token.WorkPersonID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return ledger.ErrStaleLease
				}
				return err
			}
		}
		if err := ledger.VerifyLease(ctx, tx, token); err != nil {
			return err
		}
		switch release.Outcome {
		case "retry":
			if release.NextActionAt == nil || !release.NextActionAt.After(s.runtime.Now()) {
				return errors.New("person enrichment retry release requires a future next action")
			}
			active, err := providerconsent.LockActive(ctx, tx, tx.SelectForUpdate(),
				providerconsent.PersonEnrichment, token.ProfileFingerprint)
			if err != nil {
				return fmt.Errorf("check person enrichment retry consent: %w", err)
			}
			if !active {
				return personenrichment.ErrConsentRequired
			}
			if token.AttemptID != 0 {
				var existingFailure sql.NullString
				if err := tx.QueryRowContext(ctx, `SELECT failure_class
					FROM person_enrichment_attempts WHERE id = ? AND run_id = ?`+tx.SelectForUpdate(),
					token.AttemptID, token.RunID).Scan(&existingFailure); err != nil {
					return fmt.Errorf("load person enrichment retry attempt state: %w", err)
				}
				if existingFailure.Valid && existingFailure.String == string(personenrichment.FailurePolicy) {
					return personenrichment.ErrConsentRequired
				}
				if release.Failure == nil {
					return errors.New("active person enrichment retry release requires a safe failure")
				}
				if err := validateSafeFailure(*release.Failure); err != nil {
					return err
				}
				result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
					SET state = 'retry_wait', next_action_at = ?, failure_class = ?,
					    attempt_count = attempt_count + 1,
					    lease_owner = NULL, lease_until = NULL
					WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?`,
					release.NextActionAt.UTC(), release.Failure.Class, token.AttemptID,
					token.RunID, token.Owner, token.Fence)
				if err != nil {
					return fmt.Errorf("record active person enrichment retry release: %w", err)
				}
				if err := ledger.RequireOneLeaseRow(result); err != nil {
					return err
				}
			}
			return updateEnrichmentWorkLeaseTx(ctx, tx, token,
				`due_at = ?, lease_owner = NULL, lease_until = NULL`, release.NextActionAt.UTC())
		case "complete":
			if token.AttemptID != 0 {
				return errors.New("active person enrichment attempts complete only through the claim sink")
			}
		case "policy", "suppressed", "missing_identity":
			hasHashes := dbcore.ValidLowerSHA256(release.PayloadHash) && dbcore.ValidLowerSHA256(release.RequestHash)
			hasNoHashes := release.PayloadHash == "" && release.RequestHash == ""
			if token.AttemptID != 0 || release.PersonRevision < 0 || (!hasHashes && !hasNoHashes) {
				return errors.New("terminal work release requires revision and request hashes before an attempt")
			}
			state := "terminal"
			failureClass := release.Outcome
			if release.Outcome == "suppressed" {
				state = "suppressed"
			}
			var triggerMask int64
			var triggerGeneration string
			if err := tx.QueryRowContext(ctx, `SELECT trigger_mask, trigger_generation
				FROM person_enrichment_work WHERE person_id = ? AND profile_fingerprint = ?`,
				token.WorkPersonID, token.ProfileFingerprint).Scan(
				&triggerMask, &triggerGeneration); err != nil {
				return fmt.Errorf("load terminal work trigger: %w", err)
			}
			trigger, err := triggerFromMaskAndGeneration(triggerMask, triggerGeneration)
			if err != nil {
				return err
			}
			if hasHashes {
				_, err = tx.ExecContext(ctx, `
					INSERT INTO person_enrichment_attempts
						(run_id, person_id, profile_fingerprint, trigger_kind, trigger_generation,
						 person_revision, payload_hash, request_hash, state, lease_owner,
						 lease_fence, hard_cost_cap_enforced, reserved_cost_usd_micros,
						 failure_class, completed_at)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)
					ON CONFLICT (request_hash) DO NOTHING`, token.RunID, token.WorkPersonID,
					token.ProfileFingerprint, trigger.Kind, trigger.Generation, release.PersonRevision,
					release.PayloadHash, release.RequestHash, state, token.Owner, token.Fence,
					false, failureClass, s.runtime.Now())
				if err != nil {
					return fmt.Errorf("record person enrichment terminal release: %w", err)
				}
			}
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM person_enrichment_work
			WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
			  AND lease_owner = ? AND lease_fence = ?
			  AND ((? = 0 AND active_attempt_id IS NULL) OR active_attempt_id = ?)
			  AND NOT has_fresh_trigger`,
			token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.Owner,
			token.Fence, token.AttemptID, token.AttemptID)
		if err != nil {
			return fmt.Errorf("release person enrichment work: %w", err)
		}
		if deleted, err := result.RowsAffected(); err != nil {
			return err
		} else if deleted == 1 {
			return nil
		}
		var hasFreshTrigger bool
		if err := tx.QueryRowContext(ctx, `SELECT has_fresh_trigger
			FROM person_enrichment_work
			WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
			  AND lease_owner = ? AND lease_fence = ?
			  AND ((? = 0 AND active_attempt_id IS NULL) OR active_attempt_id = ?)`,
			token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.Owner,
			token.Fence, token.AttemptID, token.AttemptID).Scan(&hasFreshTrigger); err != nil {
			return fmt.Errorf("load coalesced person enrichment work release: %w", err)
		}
		if !hasFreshTrigger {
			return errors.New("person enrichment work release changed without a fresh trigger")
		}
		result, err = tx.ExecContext(ctx, `UPDATE person_enrichment_work
			SET run_id = NULL, lease_owner = NULL, lease_until = NULL, has_fresh_trigger = FALSE
			WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
			  AND lease_owner = ? AND lease_fence = ?
			  AND ((? = 0 AND active_attempt_id IS NULL) OR active_attempt_id = ?)`,
			token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.Owner,
			token.Fence, token.AttemptID, token.AttemptID)
		if err != nil {
			return fmt.Errorf("retain coalesced person enrichment work release: %w", err)
		}
		return ledger.RequireOneLeaseRow(result)
	})
}

func (s *Store) BeginAttempt(
	ctx context.Context, token personenrichment.LeaseToken, start personenrichment.AttemptStart,
) (*personenrichment.DurableAttempt, bool, error) {
	if err := validateAttemptStart(token, start); err != nil {
		return nil, false, err
	}
	var attempt *personenrichment.DurableAttempt
	var created bool
	var stalePublication bool
	var budgetExhausted error
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("begin_before_authority_lock")
		}
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("begin_before_person_lock")
		}
		currentRevision, err := ledger.LockPerson(ctx, tx, start.PersonID)
		if err != nil {
			return err
		}
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("begin_person_locked")
		}
		work, err := ledger.LockWorkState(ctx, tx, token)
		if err != nil {
			return err
		}
		if start.RequireActiveConsent {
			active, consentErr := providerconsent.LockActive(ctx, tx, tx.SelectForUpdate(),
				providerconsent.PersonEnrichment, start.ProfileFingerprint)
			if consentErr != nil {
				return fmt.Errorf("check person enrichment begin consent: %w", consentErr)
			}
			if !active {
				return personenrichment.ErrConsentRequired
			}
		}
		if work.ActiveID.Valid {
			activeToken := token
			activeToken.AttemptID = work.ActiveID.Int64
			existing, err := loadDurableAttemptTx(ctx, tx, activeToken)
			if err != nil {
				return err
			}
			if existing.RunID != start.RunID || existing.Token.WorkPersonID != start.PersonID ||
				existing.Token.ProfileFingerprint != start.ProfileFingerprint {
				return ErrActiveAttemptConflict
			}
			if work.HasFreshTrigger || currentRevision != start.PersonRevision ||
				currentRevision != existing.PersonRevision {
				if !work.HasFreshTrigger {
					if err := ledger.PutWork(ctx, tx, ledger.TriggerInput{
						PersonID: start.PersonID, ProfileFingerprint: start.ProfileFingerprint,
						Kind:       personenrichment.TriggerIdentity,
						Generation: "revision:" + strconv.FormatInt(currentRevision, 10),
						DueAt:      s.runtime.Now(),
					}); err != nil {
						return err
					}
				}
				if _, err := ledger.ReconcileCost(
					ctx, tx, existing.ID,
					personenrichment.Cost{Currency: "USD"}, false, s.runtime.Now(),
				); err != nil {
					return err
				}
				result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
					SET state = 'terminal', completed_at = ?, failure_class = ?,
					    next_action_at = NULL, lease_owner = NULL, lease_until = NULL
					WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?`,
					s.runtime.Now(), personenrichment.FailurePolicy, existing.ID,
					token.RunID, token.Owner, token.Fence)
				if err != nil {
					return fmt.Errorf("terminalize stale person enrichment attempt: %w", err)
				}
				if err := ledger.RequireOneLeaseRow(result); err != nil {
					return err
				}
				activeToken.AttemptID = existing.ID
				if err := ledger.SettleTerminalWork(ctx, tx, activeToken, nil); err != nil {
					return err
				}
				stalePublication = true
				return nil
			}
			var requestHash string
			var failureClass sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT request_hash, failure_class FROM person_enrichment_attempts WHERE id = ?`,
				existing.ID).Scan(&requestHash, &failureClass); err != nil {
				return fmt.Errorf("read active person enrichment request hash: %w", err)
			}
			if failureClass.Valid && failureClass.String == string(personenrichment.FailurePolicy) {
				return personenrichment.ErrConsentRequired
			}
			if requestHash != start.RequestHash {
				return ErrActiveAttemptConflict
			}
			if err := ledger.RecheckSuppressions(
				ctx, tx, start.CheckedIdentifiers); err != nil {
				return err
			}
			if err := ledger.RecheckDeletionSuppressions(
				ctx, tx, start.LegacyDeletionCheckedIdentifiers); err != nil {
				return err
			}
			if err := bindPersonEnrichmentAttemptIdentifiersTx(
				ctx, tx, existing.ID, start.CheckedIdentifiers); err != nil {
				return err
			}
			if existing.State == "retry_wait" && existing.JobID == "" && existing.RequestID == "" {
				result, updateErr := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
					SET state = 'starting', next_action_at = NULL, failure_class = NULL
					WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?
					  AND state = 'retry_wait' AND provider_request_id IS NULL AND provider_job_id IS NULL`,
					existing.ID, token.RunID, token.Owner, token.Fence)
				if updateErr != nil {
					return fmt.Errorf("restart retryable person enrichment start: %w", updateErr)
				}
				if err := ledger.RequireOneLeaseRow(result); err != nil {
					return err
				}
				existing.State = "starting"
			}
			attempt = existing
			return nil
		}
		if work.HasFreshTrigger || currentRevision != start.PersonRevision {
			result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
				SET run_id = NULL, lease_owner = NULL, lease_until = NULL,
				    active_attempt_id = NULL, has_fresh_trigger = FALSE
				WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
				  AND lease_owner = ? AND lease_fence = ? AND active_attempt_id IS NULL`,
				token.WorkPersonID, token.ProfileFingerprint, token.RunID, token.Owner, token.Fence)
			if err != nil {
				return fmt.Errorf("detach stale person enrichment publication: %w", err)
			}
			if err := ledger.RequireOneLeaseRow(result); err != nil {
				return err
			}
			stalePublication = true
			return nil
		}

		var existingID, existingRunID, existingPersonID int64
		var existingFingerprint string
		err = tx.QueryRowContext(ctx, `SELECT id, run_id, person_id, profile_fingerprint
			FROM person_enrichment_attempts WHERE request_hash = ?`, start.RequestHash).Scan(
			&existingID, &existingRunID, &existingPersonID, &existingFingerprint)
		if err == nil {
			if existingRunID != start.RunID || existingPersonID != start.PersonID ||
				existingFingerprint != start.ProfileFingerprint {
				return ErrRequestHashConflict
			}
			existingToken := token
			existingToken.AttemptID = existingID
			attempt, err = loadDurableAttemptTx(ctx, tx, existingToken)
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check person enrichment request replay: %w", err)
		}
		if err := ledger.RecheckSuppressions(
			ctx, tx, start.CheckedIdentifiers); err != nil {
			return err
		}
		if err := ledger.RecheckDeletionSuppressions(
			ctx, tx, start.LegacyDeletionCheckedIdentifiers); err != nil {
			return err
		}
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("begin_suppressions_rechecked")
		}

		policy, err := loadPersonEnrichmentBudgetPolicyTx(ctx, tx, start.ProfileFingerprint)
		if err != nil {
			return err
		}
		var startsDisabled bool
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE((SELECT starts_disabled FROM person_enrichment_profile_accounting
			                 WHERE profile_fingerprint = ?), FALSE)`,
			start.ProfileFingerprint).Scan(&startsDisabled); err != nil {
			return fmt.Errorf("check person enrichment accounting state: %w", err)
		}
		if startsDisabled {
			return personenrichment.ErrAccountingDisabled
		}
		hardCostConfigured := policy.MaxCostUSDMicrosPerPersonPerDay > 0 ||
			policy.MaxCostUSDMicrosPerRun > 0 || policy.MaxCostUSDMicrosPerDay > 0
		if hardCostConfigured != start.HardCostCap {
			return errors.New("person enrichment hard-cost enforcement does not match the immutable profile")
		}

		// One clock reading picks the budget day and the deferral target, so the
		// target is always after the time it is checked against.
		now := s.runtime.Now()
		if err := s.reservePersonEnrichmentBudgetTx(ctx, tx, policy, start, now); err != nil {
			if !errors.Is(err, personenrichment.ErrRequestBudgetExceeded) && !errors.Is(err, personenrichment.ErrCostBudgetExceeded) {
				return err
			}
			budgetReset := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
			if deferErr := deferEnrichmentWorkTx(ctx, tx, token, budgetReset, now); deferErr != nil {
				return deferErr
			}
			budgetExhausted = err
			return nil
		}
		bound := start.GuaranteedMaxCost.AmountMicros
		startMask, err := ledger.TriggerMask(start.Trigger.Kind)
		if err != nil {
			return err
		}

		var id int64
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO person_enrichment_attempts
				(run_id, person_id, profile_fingerprint, trigger_kind, trigger_generation,
				 person_revision, payload_hash, request_hash, state, lease_owner,
				 lease_fence, lease_until, attempt_count, hard_cost_cap_enforced,
				 reserved_cost_usd_micros, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'starting', ?, ?,
			        (SELECT lease_until FROM person_enrichment_work
			         WHERE person_id = ? AND profile_fingerprint = ?), 1, ?, ?, ?)
			RETURNING id`, start.RunID, start.PersonID, start.ProfileFingerprint,
			start.Trigger.Kind, start.Trigger.Generation, start.PersonRevision,
			start.PayloadHash, start.RequestHash, token.Owner, token.Fence,
			start.PersonID, start.ProfileFingerprint, start.HardCostCap, bound,
			s.runtime.Now()).Scan(&id); err != nil {
			return fmt.Errorf("insert person enrichment attempt: %w", err)
		}
		if err := bindPersonEnrichmentAttemptIdentifiersTx(
			ctx, tx, id, start.CheckedIdentifiers); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
			SET active_attempt_id = ?, trigger_mask = ?, trigger_generation = ?,
			    has_fresh_trigger = FALSE
			WHERE person_id = ? AND profile_fingerprint = ?
			  AND run_id = ? AND lease_owner = ? AND lease_fence = ? AND active_attempt_id IS NULL`,
			id, startMask,
			strings.TrimSpace(start.Trigger.Generation), token.WorkPersonID,
			token.ProfileFingerprint, token.RunID, token.Owner, token.Fence)
		if err != nil {
			return fmt.Errorf("bind person enrichment active attempt: %w", err)
		}
		if err := ledger.RequireOneLeaseRow(result); err != nil {
			return err
		}
		created = true
		attemptToken := token
		attemptToken.AttemptID = id
		attempt, err = loadDurableAttemptTx(ctx, tx, attemptToken)
		return err
	})
	if err == nil && stalePublication {
		return nil, false, ledger.ErrStaleLease
	}
	if err == nil && budgetExhausted != nil {
		return nil, false, budgetExhausted
	}
	return attempt, created, err
}

func validateAttemptStart(token personenrichment.LeaseToken, start personenrichment.AttemptStart) error {
	if start.RunID != token.RunID || start.PersonID != token.WorkPersonID ||
		start.ProfileFingerprint != token.ProfileFingerprint ||
		start.PersonRevision < 0 || !dbcore.ValidLowerSHA256(start.PayloadHash) ||
		!dbcore.ValidLowerSHA256(start.RequestHash) || strings.TrimSpace(start.Trigger.Generation) == "" {
		return errors.New("person enrichment attempt start does not match its lease")
	}
	if _, err := ledger.TriggerMask(start.Trigger.Kind); err != nil {
		return err
	}
	if start.HardCostCap {
		if err := start.GuaranteedMaxCost.ValidateGuaranteed(); err != nil {
			return fmt.Errorf("validate guaranteed enrichment cost: %w", err)
		}
	} else if start.GuaranteedMaxCost != (personenrichment.Cost{}) {
		return errors.New("request-only enrichment attempt requires a zero guaranteed maximum cost")
	}
	for i, digest := range start.CheckedIdentifiers {
		if err := ledger.ValidateSuppressionLookup(digest); err != nil {
			return fmt.Errorf("validate checked person enrichment identifier %d: %w", i, err)
		}
	}
	for i, digest := range start.LegacyDeletionCheckedIdentifiers {
		if err := ledger.ValidateSuppressionLookup(digest); err != nil {
			return fmt.Errorf("validate legacy deletion checked person enrichment identifier %d: %w", i, err)
		}
	}
	return nil
}

func bindPersonEnrichmentAttemptIdentifiersTx(
	ctx context.Context, tx dbcore.BoundTx, attemptID int64,
	digests []personenrichment.SuppressionDigest,
) error {
	for i, digest := range digests {
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_enrichment_attempt_identifiers
			(attempt_id, provider_namespace, identifier_class, normalization_version, key_id, digest)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (attempt_id, provider_namespace, identifier_class,
			             normalization_version, key_id, digest) DO NOTHING`,
			attemptID, digest.ProviderNamespace, digest.IdentifierClass,
			digest.NormalizationVersion, digest.KeyID, digest.Digest); err != nil {
			return fmt.Errorf("record checked person enrichment identifier %d: %w", i, err)
		}
	}
	return nil
}

func (s *Store) reservePersonEnrichmentBudgetTx(
	ctx context.Context, tx dbcore.BoundTx, policy personEnrichmentBudgetPolicy,
	start personenrichment.AttemptStart, now time.Time,
) error {
	utcDay := now.UTC().Format("2006-01-02")
	if err := ensurePersonEnrichmentBudgetCountersTx(ctx, tx, start, utcDay); err != nil {
		return err
	}
	if s.runtime.Hooks.Budget != nil && s.db.IsPostgreSQL() {
		s.runtime.Hooks.Budget()
	}

	runCounter, personCounter, dayCounter, err := ledger.LockCounters(
		ctx, tx, start.RunID, start.PersonID, start.ProfileFingerprint, utcDay)
	if err != nil {
		return err
	}
	if runCounter.RequestsStarted >= policy.MaxRequestsPerRun ||
		dayCounter.RequestsStarted >= policy.MaxRequestsPerDay {
		return personenrichment.ErrRequestBudgetExceeded
	}
	bound := start.GuaranteedMaxCost.AmountMicros
	if start.HardCostCap &&
		((policy.MaxCostUSDMicrosPerPersonPerDay > 0 &&
			personCounter.CostChargedUSDMicros+personCounter.CostReservedUSDMicros+bound > policy.MaxCostUSDMicrosPerPersonPerDay) ||
			(policy.MaxCostUSDMicrosPerRun > 0 &&
				runCounter.CostChargedUSDMicros+runCounter.CostReservedUSDMicros+bound > policy.MaxCostUSDMicrosPerRun) ||
			(policy.MaxCostUSDMicrosPerDay > 0 &&
				dayCounter.CostChargedUSDMicros+dayCounter.CostReservedUSDMicros+bound > policy.MaxCostUSDMicrosPerDay)) {
		return personenrichment.ErrCostBudgetExceeded
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_run_counters
		SET requests_started = requests_started + 1,
		    cost_reserved_usd_micros = cost_reserved_usd_micros + ? WHERE run_id = ?`,
		bound, start.RunID); err != nil {
		return fmt.Errorf("reserve run enrichment budget: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_person_day_counters
		SET requests_started = requests_started + 1,
		    cost_reserved_usd_micros = cost_reserved_usd_micros + ?
		WHERE person_id = ? AND profile_fingerprint = ? AND utc_day = ?`,
		bound, start.PersonID, start.ProfileFingerprint, utcDay); err != nil {
		return fmt.Errorf("reserve person-day enrichment budget: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_day_counters
		SET requests_started = requests_started + 1,
		    cost_reserved_usd_micros = cost_reserved_usd_micros + ?
		WHERE profile_fingerprint = ? AND utc_day = ?`,
		bound, start.ProfileFingerprint, utcDay); err != nil {
		return fmt.Errorf("reserve day enrichment budget: %w", err)
	}
	return nil
}

func ensurePersonEnrichmentBudgetCountersTx(
	ctx context.Context, tx dbcore.BoundTx, start personenrichment.AttemptStart, utcDay string,
) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_enrichment_run_counters (run_id)
		VALUES (?) ON CONFLICT (run_id) DO NOTHING`, start.RunID); err != nil {
		return fmt.Errorf("initialize run budget counter: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_enrichment_person_day_counters
		(person_id, profile_fingerprint, utc_day) VALUES (?, ?, ?)
		ON CONFLICT (person_id, profile_fingerprint, utc_day) DO NOTHING`,
		start.PersonID, start.ProfileFingerprint, utcDay); err != nil {
		return fmt.Errorf("initialize person-day budget counter: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_enrichment_day_counters
		(profile_fingerprint, utc_day) VALUES (?, ?)
		ON CONFLICT (profile_fingerprint, utc_day) DO NOTHING`,
		start.ProfileFingerprint, utcDay); err != nil {
		return fmt.Errorf("initialize day budget counter: %w", err)
	}
	return nil
}

func (s *Store) RecordProviderStarted(
	ctx context.Context, token personenrichment.LeaseToken, started personenrichment.Attempt,
) error {
	if err := started.Validate(); err != nil {
		return err
	}
	if started.State != personenrichment.AttemptPending {
		return errors.New("provider start recording requires an asynchronous pending attempt")
	}
	if strings.TrimSpace(started.AdapterVersion) == "" || strings.TrimSpace(started.SchemaVersion) == "" ||
		!dbcore.ValidLowerSHA256(started.ProgramFingerprint) ||
		(started.GeneratedSchema != dbcore.ValidLowerSHA256(started.GeneratedSchemaHash)) {
		return errors.New("provider start requires immutable adapter, schema, and program metadata")
	}
	if started.StartedAt.IsZero() {
		return errors.New("pending provider start requires exact provider start time")
	}
	var targetsJSON any
	if started.GeneratedSchema && started.JobID != "" {
		encoded, _, err := personenrichment.EncodeDurableAttemptTargets(started.Targets)
		if err != nil {
			return fmt.Errorf("encode provider start targets: %w", err)
		}
		targetsJSON = encoded
	} else if len(started.Targets) != 0 {
		return errors.New("only generated asynchronous provider starts may carry durable targets")
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.VerifyLease(ctx, tx, token); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
			SET state = 'pending', provider_request_id = ?, provider_job_id = ?,
			    adapter_version = ?, schema_version = ?, generated_schema = ?,
			    generated_schema_hash = ?, targets_json = ?, program_fingerprint = ?,
			    provider_started_at = ?, dispatch_authorized_at = NULL
			WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?
			  AND state = 'starting' AND dispatch_authorized_at IS NOT NULL`, ledger.NullableOpaqueID(started.RequestID), ledger.NullableOpaqueID(started.JobID),
			strings.TrimSpace(started.AdapterVersion), strings.TrimSpace(started.SchemaVersion),
			started.GeneratedSchema, ledger.NullableTrimmed(started.GeneratedSchemaHash),
			targetsJSON, started.ProgramFingerprint, nullableProviderStartedAt(started),
			token.AttemptID, token.RunID, token.Owner, token.Fence)
		if err != nil {
			return fmt.Errorf("record person enrichment provider start: %w", err)
		}
		return ledger.RequireOneLeaseRow(result)
	})
}

func (s *Store) AuthorizeAttemptPoll(
	ctx context.Context, token personenrichment.LeaseToken,
	checkedIdentifiers []personenrichment.SuppressionDigest,
	legacyDeletionDigests ...personenrichment.SuppressionDigest,
) error {
	if token.AttemptID <= 0 {
		return errors.New("person enrichment poll authorization requires an active attempt")
	}
	for i, digest := range checkedIdentifiers {
		if err := ledger.ValidateSuppressionLookup(digest); err != nil {
			return fmt.Errorf("validate checked poll identifier %d: %w", i, err)
		}
	}
	for i, digest := range legacyDeletionDigests {
		if err := ledger.ValidateSuppressionLookup(digest); err != nil {
			return fmt.Errorf("validate legacy deletion poll identifier %d: %w", i, err)
		}
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		currentRevision, err := ledger.LockPerson(
			ctx, tx, token.WorkPersonID)
		if err != nil {
			return err
		}
		if err := ledger.VerifyLease(ctx, tx, token); err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM person_tracking tracked
			JOIN `+providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+` consent ON consent.fingerprint = ?
			WHERE tracked.person_id = ?)`, token.ProfileFingerprint,
			token.WorkPersonID).Scan(&active); err != nil {
			return fmt.Errorf("check person enrichment poll authority: %w", err)
		}
		if !active {
			return personenrichment.ErrConsentRequired
		}
		var attemptRevision int64
		var failureClass sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT person_revision, failure_class
			FROM person_enrichment_attempts
			WHERE id = ? AND run_id = ? AND person_id = ? AND profile_fingerprint = ?
			  AND lease_owner = ? AND lease_fence = ? AND state = 'pending'
			  AND provider_job_id IS NOT NULL AND dispatch_authorized_at IS NULL`,
			token.AttemptID, token.RunID, token.WorkPersonID, token.ProfileFingerprint,
			token.Owner, token.Fence).Scan(&attemptRevision, &failureClass); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ledger.ErrStaleLease
			}
			return fmt.Errorf("load person enrichment poll revision: %w", err)
		}
		if failureClass.Valid && failureClass.String == string(personenrichment.FailurePolicy) {
			return personenrichment.ErrConsentRequired
		}
		if attemptRevision != currentRevision {
			return ledger.ErrStaleLease
		}
		digests, err := ledger.LoadAttemptIdentifiers(ctx, tx, token.AttemptID)
		if err != nil {
			return err
		}
		if err := ledger.RecheckSuppressions(ctx, tx, digests); err != nil {
			return err
		}
		if err := ledger.RecheckSuppressions(ctx, tx, checkedIdentifiers); err != nil {
			return err
		}
		if err := ledger.RecheckDeletionSuppressions(ctx, tx, legacyDeletionDigests); err != nil {
			return err
		}
		if err := bindPersonEnrichmentAttemptIdentifiersTx(ctx, tx, token.AttemptID, checkedIdentifiers); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
			SET dispatch_authorized_at = ?
			WHERE id = ? AND run_id = ? AND person_id = ? AND profile_fingerprint = ?
			  AND lease_owner = ? AND lease_fence = ? AND state = 'pending'
			  AND provider_job_id IS NOT NULL AND dispatch_authorized_at IS NULL`,
			s.runtime.Now(), token.AttemptID, token.RunID, token.WorkPersonID,
			token.ProfileFingerprint, token.Owner, token.Fence)
		if err != nil {
			return fmt.Errorf("authorize person enrichment poll: %w", err)
		}
		return ledger.RequireOneLeaseRow(result)
	})
}

func (s *Store) AuthorizeAttemptDispatch(
	ctx context.Context, token personenrichment.LeaseToken, legacyDeletionDigests ...personenrichment.SuppressionDigest,
) error {
	if token.AttemptID <= 0 {
		return errors.New("person enrichment dispatch authorization requires an active attempt")
	}
	for i, digest := range legacyDeletionDigests {
		if err := ledger.ValidateSuppressionLookup(digest); err != nil {
			return fmt.Errorf("validate legacy deletion dispatch identifier %d: %w", i, err)
		}
	}
	staleRevision := false
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		currentRevision, err := ledger.LockPerson(
			ctx, tx, token.WorkPersonID)
		if err != nil {
			return err
		}
		if err := ledger.VerifyLease(ctx, tx, token); err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM person_tracking tracked
			JOIN `+providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+` consent ON consent.fingerprint = ?
			WHERE tracked.person_id = ?)`, token.ProfileFingerprint,
			token.WorkPersonID).Scan(&active); err != nil {
			return fmt.Errorf("check person enrichment dispatch authority: %w", err)
		}
		if !active {
			return personenrichment.ErrConsentRequired
		}
		var attemptRevision int64
		var failureClass sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT person_revision, failure_class
			FROM person_enrichment_attempts
			WHERE id = ? AND run_id = ? AND person_id = ? AND profile_fingerprint = ?
			  AND lease_owner = ? AND lease_fence = ? AND state = 'starting'`,
			token.AttemptID, token.RunID, token.WorkPersonID, token.ProfileFingerprint,
			token.Owner, token.Fence).Scan(&attemptRevision, &failureClass); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ledger.ErrStaleLease
			}
			return fmt.Errorf("load person enrichment dispatch revision: %w", err)
		}
		if failureClass.Valid && failureClass.String == string(personenrichment.FailurePolicy) {
			return personenrichment.ErrConsentRequired
		}
		if attemptRevision != currentRevision {
			now := s.runtime.Now()
			if err := ledger.PutWork(ctx, tx, ledger.TriggerInput{
				PersonID: token.WorkPersonID, ProfileFingerprint: token.ProfileFingerprint,
				Kind:       personenrichment.TriggerIdentity,
				Generation: "revision:" + strconv.FormatInt(currentRevision, 10),
				DueAt:      now,
			}); err != nil {
				return err
			}
			if _, err := ledger.ReconcileCost(ctx, tx,
				token.AttemptID, personenrichment.Cost{Currency: "USD"}, false, now); err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
				SET state = 'terminal', completed_at = ?, failure_class = ?,
				    next_action_at = NULL, lease_owner = NULL, lease_until = NULL
				WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?
				  AND state = 'starting'`, now, personenrichment.FailurePolicy,
				token.AttemptID, token.RunID, token.Owner, token.Fence)
			if err != nil {
				return fmt.Errorf("terminalize stale person enrichment dispatch: %w", err)
			}
			if err := ledger.RequireOneLeaseRow(result); err != nil {
				return err
			}
			if err := ledger.SettleTerminalWork(ctx, tx, token, nil); err != nil {
				return err
			}
			staleRevision = true
			return nil
		}
		digests, err := ledger.LoadAttemptIdentifiers(ctx, tx, token.AttemptID)
		if err != nil {
			return err
		}
		if err := ledger.RecheckSuppressions(ctx, tx, digests); err != nil {
			return err
		}
		if err := ledger.RecheckDeletionSuppressions(ctx, tx, legacyDeletionDigests); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
			SET dispatch_authorized_at = ?
			WHERE id = ? AND run_id = ? AND person_id = ? AND profile_fingerprint = ?
			  AND lease_owner = ? AND lease_fence = ? AND state = 'starting'`, s.runtime.Now(), token.AttemptID,
			token.RunID, token.WorkPersonID, token.ProfileFingerprint, token.Owner, token.Fence)
		if err != nil {
			return fmt.Errorf("authorize person enrichment dispatch: %w", err)
		}
		return ledger.RequireOneLeaseRow(result)
	})
	if err == nil && staleRevision {
		return ledger.ErrStaleLease
	}
	return err
}

func (s *Store) SchedulePoll(
	ctx context.Context, token personenrichment.LeaseToken, pending personenrichment.Result,
) error {
	if err := pending.Validate(); err != nil {
		return err
	}
	if pending.State != personenrichment.ResultPending || pending.PollAfter <= 0 {
		return errors.New("person enrichment poll schedule requires a pending result and positive delay")
	}
	next := s.runtime.Now().Add(pending.PollAfter)
	return s.schedulePersonEnrichmentAction(ctx, token, "pending", nil, &pending, next)
}

func (s *Store) ScheduleRetry(
	ctx context.Context, token personenrichment.LeaseToken, retry personenrichment.RetryUpdate,
) error {
	if err := validateSafeFailure(retry.Failure); err != nil {
		return err
	}
	if !retry.NextActionAt.After(s.runtime.Now()) {
		return errors.New("person enrichment retry must be scheduled in the future")
	}
	return s.schedulePersonEnrichmentAction(ctx, token, "retry_wait", &retry.Failure, nil, retry.NextActionAt.UTC())
}

func (s *Store) schedulePersonEnrichmentAction(
	ctx context.Context, token personenrichment.LeaseToken, state string,
	failure *personenrichment.SafeFailure, pending *personenrichment.Result, next time.Time,
) error {
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		if _, err := ledger.LockPerson(ctx, tx, token.WorkPersonID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ledger.ErrStaleLease
			}
			return err
		}
		if err := ledger.VerifyLease(ctx, tx, token); err != nil {
			return err
		}
		active, err := providerconsent.LockActive(ctx, tx, tx.SelectForUpdate(),
			providerconsent.PersonEnrichment, token.ProfileFingerprint)
		if err != nil {
			return fmt.Errorf("check person enrichment schedule consent: %w", err)
		}
		if !active {
			return personenrichment.ErrConsentRequired
		}
		var existingFailure sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT failure_class
			FROM person_enrichment_attempts WHERE id = ? AND run_id = ?`+tx.SelectForUpdate(),
			token.AttemptID, token.RunID).Scan(&existingFailure); err != nil {
			return fmt.Errorf("load person enrichment schedule attempt state: %w", err)
		}
		if existingFailure.Valid && existingFailure.String == string(personenrichment.FailurePolicy) {
			return personenrichment.ErrConsentRequired
		}
		if pending != nil {
			var requestID, jobID, adapter, schema, generatedHash sql.NullString
			var generated bool
			if err := tx.QueryRowContext(ctx, `SELECT provider_request_id, provider_job_id,
				adapter_version, schema_version, generated_schema, generated_schema_hash
				FROM person_enrichment_attempts WHERE id = ? AND run_id = ?`+tx.SelectForUpdate(),
				token.AttemptID, token.RunID).Scan(&requestID, &jobID, &adapter, &schema,
				&generated, &generatedHash); err != nil {
				return fmt.Errorf("load person enrichment poll binding: %w", err)
			}
			if pending.RequestID != requestID.String || pending.JobID != jobID.String ||
				pending.AdapterVersion != adapter.String || pending.SchemaVersion != schema.String ||
				pending.GeneratedSchema != generated || pending.GeneratedSchemaHash != generatedHash.String {
				return errors.New("person enrichment poll result does not match the bound provider job")
			}
		}
		var failureClass any
		incrementAttempt := int64(0)
		if failure != nil {
			failureClass = string(failure.Class)
			incrementAttempt = 1
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
			SET state = ?, next_action_at = ?, failure_class = ?,
			    attempt_count = attempt_count + ?,
			    dispatch_authorized_at = NULL, lease_owner = NULL, lease_until = NULL
			WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?`,
			state, next, failureClass, incrementAttempt,
			token.AttemptID, token.RunID, token.Owner, token.Fence)
		if err != nil {
			return fmt.Errorf("schedule person enrichment action: %w", err)
		}
		if err := ledger.RequireOneLeaseRow(result); err != nil {
			return err
		}
		return updateEnrichmentWorkLeaseTx(ctx, tx, token,
			`due_at = ?, lease_owner = NULL, lease_until = NULL`, next)
	})
}

func (s *Store) MarkUncertainStart(
	ctx context.Context, token personenrichment.LeaseToken, failure personenrichment.SafeFailure,
) error {
	if err := validateSafeFailure(failure); err != nil {
		return err
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.VerifyLease(ctx, tx, token); err != nil {
			return err
		}
		// An ambiguous start is terminal for scheduling but keeps its distinct
		// audit state. Charge the reserved maximum because the provider may have
		// accepted the request, then detach the work without replaying it.
		if _, err := ledger.ReconcileCost(ctx, tx, token.AttemptID,
			personenrichment.Cost{}, true, s.runtime.Now()); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
			SET state = 'uncertain_start', failure_class = ?, completed_at = ?,
			    next_action_at = NULL, lease_owner = NULL, lease_until = NULL
			WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?`,
			personenrichment.FailureUncertainStart, s.runtime.Now(),
			token.AttemptID, token.RunID, token.Owner, token.Fence)
		if err != nil {
			return fmt.Errorf("mark uncertain person enrichment start: %w", err)
		}
		if err := ledger.RequireOneLeaseRow(result); err != nil {
			return err
		}
		return ledger.SettleTerminalWork(ctx, tx, token, nil)
	})
}

func (s *Store) MarkTerminal(
	ctx context.Context, token personenrichment.LeaseToken, failure personenrichment.SafeFailure,
) error {
	if err := validateSafeFailure(failure); err != nil {
		return err
	}
	state := "terminal"
	switch failure.Class {
	case personenrichment.FailureIdentityRejected:
		state = "identity_rejected"
	case personenrichment.FailureSuppressed:
		state = "suppressed"
	case personenrichment.FailurePolicy, personenrichment.FailureProfileUnavailable, personenrichment.FailureRateLimited,
		personenrichment.FailureTransient, personenrichment.FailureInvalidOutput,
		personenrichment.FailureTerminal, personenrichment.FailureUncertainStart, personenrichment.FailureCredentialRejected, personenrichment.FailurePaymentRequired:
		// The default terminal state is correct for every other safe failure.
	}
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		currentRevision, err := ledger.LockPerson(
			ctx, tx, token.WorkPersonID)
		if errors.Is(err, sql.ErrNoRows) {
			return ledger.ErrStaleLease
		}
		if err != nil {
			return err
		}
		if err := ledger.VerifyLease(ctx, tx, token); err != nil {
			return err
		}
		var attemptRevision int64
		if err := tx.QueryRowContext(ctx, `SELECT person_revision
			FROM person_enrichment_attempts
			WHERE id = ? AND run_id = ? AND person_id = ? AND profile_fingerprint = ?`,
			token.AttemptID, token.RunID, token.WorkPersonID,
			token.ProfileFingerprint).Scan(&attemptRevision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ledger.ErrStaleLease
			}
			return fmt.Errorf("load terminal person enrichment attempt revision: %w", err)
		}
		if _, err := ledger.ReconcileCost(ctx, tx, token.AttemptID,
			personenrichment.Cost{}, true, s.runtime.Now()); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
			SET state = ?, failure_class = ?, completed_at = ?, next_action_at = NULL,
			    lease_owner = NULL, lease_until = NULL
			WHERE id = ? AND run_id = ? AND lease_owner = ? AND lease_fence = ?`,
			state, failure.Class, s.runtime.Now(), token.AttemptID,
			token.RunID, token.Owner, token.Fence)
		if err != nil {
			return fmt.Errorf("mark terminal person enrichment attempt: %w", err)
		}
		if err := ledger.RequireOneLeaseRow(result); err != nil {
			return err
		}
		if attemptRevision == currentRevision ||
			failure.Class == personenrichment.FailurePolicy ||
			failure.Class == personenrichment.FailureSuppressed {
			return ledger.SettleTerminalWork(ctx, tx, token, nil)
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM person_tracking tracked
			JOIN `+providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+` consent ON consent.fingerprint = ?
			WHERE tracked.person_id = ?)`, token.ProfileFingerprint,
			token.WorkPersonID).Scan(&active); err != nil {
			return fmt.Errorf("check person enrichment terminal refresh authority: %w", err)
		}
		if !active {
			return ledger.SettleTerminalWork(ctx, tx, token, nil)
		}
		return ledger.SettleTerminalWork(ctx, tx, token, &ledger.TriggerInput{
			PersonID: token.WorkPersonID, ProfileFingerprint: token.ProfileFingerprint,
			Kind:       personenrichment.TriggerIdentity,
			Generation: "revision:" + strconv.FormatInt(currentRevision, 10),
			DueAt:      s.runtime.Now(),
		})
	})
}
func (s *Store) GetPersonEnrichmentAttemptContext(
	ctx context.Context, id int64,
) (*PersonEnrichmentAttempt, error) {
	if id <= 0 {
		return nil, errors.New("person enrichment attempt ID must be positive")
	}
	attempt, err := scanPersonEnrichmentAttempt(s.db.QueryRowContext(ctx,
		personEnrichmentAttemptSelect+` WHERE id = ?`, id))
	if err != nil {
		return nil, fmt.Errorf("get person enrichment attempt: %w", err)
	}
	return attempt, nil
}

// HasPersonEnrichmentAttemptsContext reports whether a person has any enrichment
// history, including attempts made before enrichment was disabled.
func (s *Store) HasPersonEnrichmentAttemptsContext(ctx context.Context, personID int64) (bool, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_enrichment_attempts WHERE person_id = ?)`, personID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check person enrichment history for deletion: %w", err)
	}
	return exists, nil
}

func (s *Store) ListPersonEnrichmentAttemptsContext(
	ctx context.Context, filter PersonEnrichmentAttemptFilter,
) ([]PersonEnrichmentAttempt, error) {
	if filter.Limit < 1 || filter.Limit > 200 || filter.PersonID < 0 || filter.RunID < 0 || filter.BeforeID < 0 ||
		(filter.ProfileFingerprint != "" && !dbcore.ValidLowerSHA256(filter.ProfileFingerprint)) ||
		(filter.State != "" && !validPersonEnrichmentAttemptState(filter.State)) {
		return nil, errors.New("person enrichment attempt filter is invalid")
	}
	query := personEnrichmentAttemptSelect + ` WHERE (? = 0 OR person_id = ?)
		AND (? = '' OR profile_fingerprint = ?) AND (? = '' OR state = ?)
		AND (? = 0 OR run_id = ?) AND (? = 0 OR id < ?)
		ORDER BY id DESC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, query,
		filter.PersonID, filter.PersonID, filter.ProfileFingerprint, filter.ProfileFingerprint,
		filter.State, filter.State, filter.RunID, filter.RunID, filter.BeforeID, filter.BeforeID,
		filter.Limit)
	if err != nil {
		return nil, fmt.Errorf("list person enrichment attempts: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make([]PersonEnrichmentAttempt, 0)
	for rows.Next() {
		attempt, err := scanPersonEnrichmentAttempt(rows)
		if err != nil {
			return nil, fmt.Errorf("scan person enrichment attempt: %w", err)
		}
		result = append(result, *attempt)
	}
	return result, rows.Err()
}

func validPersonEnrichmentAttemptState(state string) bool {
	switch state {
	case "queued", "starting", "pending", "retry_wait", ledger.StateSucceeded, "terminal",
		"suppressed", "identity_rejected", "uncertain_start":
		return true
	default:
		return false
	}
}

func (s *Store) ListPersonEnrichmentWorkContext(
	ctx context.Context, filter PersonEnrichmentWorkFilter,
) ([]PersonEnrichmentWork, error) {
	if filter.Limit < 1 || filter.Limit > 200 || filter.PersonID < 0 ||
		(filter.ProfileFingerprint != "" && !dbcore.ValidLowerSHA256(filter.ProfileFingerprint)) {
		return nil, errors.New("person enrichment work filter is invalid")
	}
	query := `
		SELECT person_id, profile_fingerprint, trigger_mask, trigger_generation, due_at,
		       lease_owner, lease_fence, lease_until, run_id, active_attempt_id,
		       has_fresh_trigger
		FROM person_enrichment_work
		WHERE (? = 0 OR person_id = ?) AND (? = '' OR profile_fingerprint = ?)`
	args := []any{filter.PersonID, filter.PersonID, filter.ProfileFingerprint, filter.ProfileFingerprint}
	if filter.DueBefore != nil {
		query += ` AND due_at <= ?`
		args = append(args, filter.DueBefore.UTC())
	}
	query += ` ORDER BY due_at, person_id, profile_fingerprint LIMIT ?`
	args = append(args, filter.Limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list person enrichment work: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make([]PersonEnrichmentWork, 0)
	for rows.Next() {
		var work PersonEnrichmentWork
		var dueAt, leaseUntil sqliteutil.NullableTimestamp
		var owner sql.NullString
		var runID, attemptID sql.NullInt64
		if err := rows.Scan(&work.PersonID, &work.ProfileFingerprint, &work.TriggerMask,
			&work.TriggerGeneration, &dueAt, &owner, &work.LeaseFence, &leaseUntil,
			&runID, &attemptID, &work.HasFreshTrigger); err != nil {
			return nil, fmt.Errorf("scan person enrichment work: %w", err)
		}
		if !dueAt.Valid {
			return nil, errors.New("person enrichment work has invalid due_at")
		}
		work.DueAt = dueAt.Time
		work.LeaseUntil = leaseUntil.Ptr()
		if owner.Valid {
			value := owner.String
			work.LeaseOwner = &value
		}
		if runID.Valid {
			value := runID.Int64
			work.RunID = &value
		}
		if attemptID.Valid {
			value := attemptID.Int64
			work.ActiveAttemptID = &value
		}
		result = append(result, work)
	}
	return result, rows.Err()
}

func (s *Store) GetPersonEnrichmentRunCountersContext(
	ctx context.Context, runID int64,
) (ledger.RunCounters, error) {
	var counters ledger.RunCounters
	err := s.db.QueryRowContext(ctx, `SELECT requests_started, cost_reserved_usd_micros,
		cost_charged_usd_micros FROM person_enrichment_run_counters WHERE run_id = ?`,
		runID).Scan(&counters.RequestsStarted, &counters.CostReservedUSDMicros,
		&counters.CostChargedUSDMicros)
	return counters, err
}

const personEnrichmentAttemptSelect = `SELECT id, run_id, person_id, profile_fingerprint,
	trigger_kind, trigger_generation, person_revision, payload_hash, request_hash, state,
	provider_request_id, provider_job_id, adapter_version, schema_version, generated_schema,
	generated_schema_hash, program_fingerprint, fact_generation_key, lease_owner, lease_fence, lease_until,
	next_action_at, attempt_count, hard_cost_cap_enforced, reserved_cost_usd_micros,
	actual_cost_usd_micros, failure_class, created_at, provider_started_at, completed_at
	FROM person_enrichment_attempts`

func scanPersonEnrichmentAttempt(row dbcore.Scanner) (*PersonEnrichmentAttempt, error) {
	var attempt PersonEnrichmentAttempt
	var requestID, jobID, adapter, schema, generatedHash, program, generationKey, owner, failure sql.NullString
	var leaseUntil, nextAction, createdAt, providerStartedAt, completedAt sqliteutil.NullableTimestamp
	var actual sql.NullInt64
	if err := row.Scan(&attempt.ID, &attempt.RunID, &attempt.PersonID, &attempt.ProfileFingerprint,
		&attempt.TriggerKind, &attempt.TriggerGeneration, &attempt.PersonRevision,
		&attempt.PayloadHash, &attempt.RequestHash, &attempt.State, &requestID, &jobID,
		&adapter, &schema, &attempt.GeneratedSchema, &generatedHash, &program, &generationKey, &owner,
		&attempt.LeaseFence, &leaseUntil, &nextAction, &attempt.AttemptCount,
		&attempt.HardCostCapEnforced, &attempt.ReservedCostUSDMicros, &actual,
		&failure, &createdAt, &providerStartedAt, &completedAt); err != nil {
		return nil, err
	}
	if !createdAt.Valid {
		return nil, errors.New("person enrichment attempt has invalid created_at")
	}
	attempt.CreatedAt = createdAt.Time
	attempt.ProviderStartedAt = providerStartedAt.Ptr()
	attempt.CompletedAt = completedAt.Ptr()
	attempt.LeaseUntil = leaseUntil.Ptr()
	attempt.NextActionAt = nextAction.Ptr()
	attempt.ProviderRequestID = nullStringPtr(requestID)
	attempt.ProviderJobID = nullStringPtr(jobID)
	attempt.AdapterVersion = nullStringPtr(adapter)
	attempt.SchemaVersion = nullStringPtr(schema)
	attempt.GeneratedSchemaHash = nullStringPtr(generatedHash)
	attempt.ProgramFingerprint = nullStringPtr(program)
	attempt.FactGenerationKey = nullStringPtr(generationKey)
	attempt.LeaseOwner = nullStringPtr(owner)
	attempt.FailureClass = nullStringPtr(failure)
	if actual.Valid {
		value := actual.Int64
		attempt.ActualCostUSDMicros = &value
	}
	return &attempt, nil
}

func loadDurableAttemptTx(
	ctx context.Context, tx dbcore.BoundTx, token personenrichment.LeaseToken,
) (*personenrichment.DurableAttempt, error) {
	var attempt personenrichment.DurableAttempt
	var requestID, jobID, adapter, schema, generatedHash, targetsJSON, program sql.NullString
	var next, providerStarted, created sqliteutil.NullableTimestamp
	var personID int64
	err := tx.QueryRowContext(ctx, `
		SELECT id, run_id, person_id, state, payload_hash, request_hash, person_revision,
		       trigger_kind, trigger_generation, provider_request_id, provider_job_id,
		       adapter_version, schema_version, generated_schema, generated_schema_hash,
		       targets_json, program_fingerprint, next_action_at, provider_started_at,
		       created_at, attempt_count,
		       hard_cost_cap_enforced, reserved_cost_usd_micros
		FROM person_enrichment_attempts WHERE id = ? AND run_id = ?`,
		token.AttemptID, token.RunID).Scan(&attempt.ID, &attempt.RunID, &personID,
		&attempt.State, &attempt.PayloadHash, &attempt.RequestHash, &attempt.PersonRevision,
		&attempt.Trigger.Kind, &attempt.Trigger.Generation,
		&requestID, &jobID, &adapter, &schema, &attempt.GeneratedSchema,
		&generatedHash, &targetsJSON, &program, &next, &providerStarted, &created, &attempt.AttemptCount,
		&attempt.HardCostCap, &attempt.ReservedCostMicros)
	if err != nil {
		return nil, fmt.Errorf("load bound person enrichment attempt: %w", err)
	}
	attempt.Token = token
	attempt.Token.WorkPersonID = personID
	attempt.RequestID = requestID.String
	attempt.JobID = jobID.String
	attempt.AdapterVersion = adapter.String
	attempt.SchemaVersion = schema.String
	attempt.GeneratedSchemaHash = generatedHash.String
	attempt.ProgramFingerprint = program.String
	if attempt.GeneratedSchema && jobID.Valid {
		if !targetsJSON.Valid {
			return nil, errors.New("bound generated-schema attempt has no durable targets")
		}
		attempt.Targets, err = personenrichment.DecodeDurableAttemptTargets(targetsJSON.String)
		if err != nil {
			return nil, fmt.Errorf("load bound person enrichment targets: %w", err)
		}
	} else if targetsJSON.Valid {
		return nil, errors.New("bound non-asynchronous attempt has unexpected durable targets")
	}
	if next.Valid {
		attempt.NextActionAt = next.Time
	}
	if !created.Valid {
		return nil, errors.New("bound person enrichment attempt has invalid created_at")
	}
	if jobID.Valid && !providerStarted.Valid {
		return nil, errors.New("bound asynchronous person enrichment attempt has no provider start time")
	}
	if providerStarted.Valid {
		attempt.StartedAt = providerStarted.Time
	}
	return &attempt, nil
}

func nullableProviderStartedAt(attempt personenrichment.Attempt) any {
	if attempt.StartedAt.IsZero() {
		return nil
	}
	return attempt.StartedAt.UTC()
}

var errDeferRelease = errors.New("person enrichment defer release requires no attempt and a future next action")

// deferEnrichmentWorkTx releases a lease that has no attempt and makes the work
// due again at next. The caller passes the store time that next must follow.
func deferEnrichmentWorkTx(
	ctx context.Context, tx dbcore.BoundTx, token personenrichment.LeaseToken, next, now time.Time,
) error {
	if token.AttemptID != 0 || !next.After(now) {
		return errDeferRelease
	}
	return updateEnrichmentWorkLeaseTx(ctx, tx, token,
		`due_at = ?, run_id = NULL, lease_owner = NULL, lease_until = NULL`, next.UTC())
}

func updateEnrichmentWorkLeaseTx(
	ctx context.Context, tx dbcore.BoundTx, token personenrichment.LeaseToken,
	setClause string, args ...any,
) error {
	args = append(args, token.WorkPersonID, token.ProfileFingerprint, token.RunID,
		token.Owner, token.Fence, token.AttemptID, token.AttemptID)
	result, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work SET `+setClause+`
		WHERE person_id = ? AND profile_fingerprint = ? AND run_id = ?
		  AND lease_owner = ? AND lease_fence = ?
		  AND ((? = 0 AND active_attempt_id IS NULL) OR active_attempt_id = ?)`, args...)
	if err != nil {
		return fmt.Errorf("update person enrichment work lease: %w", err)
	}
	return ledger.RequireOneLeaseRow(result)
}

func validateSafeFailure(failure personenrichment.SafeFailure) error {
	if !validPersonEnrichmentFailureClass(failure.Class) || failure.HTTPStatus < 0 || failure.HTTPStatus > 999 ||
		len(strings.TrimSpace(failure.Message)) > 512 || len(strings.TrimSpace(failure.ProviderRequestID)) > 512 {
		return errors.New("person enrichment safe failure is invalid")
	}
	return nil
}

func validPersonEnrichmentFailureClass(class personenrichment.FailureClass) bool {
	switch class {
	case personenrichment.FailurePolicy, personenrichment.FailureProfileUnavailable, personenrichment.FailureSuppressed,
		personenrichment.FailureRateLimited, personenrichment.FailureTransient,
		personenrichment.FailureInvalidOutput, personenrichment.FailureIdentityRejected,
		personenrichment.FailureTerminal, personenrichment.FailureUncertainStart, personenrichment.FailureCredentialRejected, personenrichment.FailurePaymentRequired:
		return true
	default:
		return false
	}
}

func safeFailureMessage(message string) any {
	message = strings.TrimSpace(message)
	if message == "" {
		return nil
	}
	return message
}

func loadPersonEnrichmentBudgetPolicyTx(
	ctx context.Context, tx dbcore.BoundTx, fingerprint string,
) (personEnrichmentBudgetPolicy, error) {
	var encoded string
	if err := tx.QueryRowContext(ctx, `SELECT CAST(policy_json AS TEXT)
		FROM person_enrichment_profiles WHERE fingerprint = ?`, fingerprint).Scan(&encoded); err != nil {
		return personEnrichmentBudgetPolicy{}, fmt.Errorf("load person enrichment budget policy: %w", err)
	}
	var policy personEnrichmentBudgetPolicy
	if err := json.Unmarshal([]byte(encoded), &policy); err != nil {
		return policy, fmt.Errorf("decode person enrichment budget policy: %w", err)
	}
	if policy.MaxRequestsPerRun <= 0 || policy.MaxRequestsPerDay <= 0 ||
		policy.MaxCostUSDMicrosPerPersonPerDay < 0 || policy.MaxCostUSDMicrosPerRun < 0 ||
		policy.MaxCostUSDMicrosPerDay < 0 {
		return policy, errors.New("stored person enrichment budget policy is invalid")
	}
	return policy, nil
}

func (s *Store) LoadProviderPersonIDs(
	ctx context.Context, personID int64, providerNamespace string,
) ([]string, error) {
	if personID <= 0 || strings.TrimSpace(providerNamespace) == "" {
		return nil, errors.New("provider identity lookup is invalid")
	}
	kind, _, ok := strings.Cut(providerNamespace, ":")
	if !ok || !ledger.ValidProviderNamespace(providerNamespace, kind) {
		return nil, errors.New("provider identity namespace is invalid")
	}
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT provider_person_id
		FROM person_enrichment_provider_identities
		WHERE person_id = ? AND provider_namespace = ?
		ORDER BY provider_person_id`), personID, providerNamespace)
	if err != nil {
		return nil, fmt.Errorf("load provider person identities: %w", err)
	}
	defer func() { _ = rows.Close() }()
	identities := make([]string, 0)
	for rows.Next() {
		var identity string
		if err := rows.Scan(&identity); err != nil {
			return nil, fmt.Errorf("scan provider person identity: %w", err)
		}
		identities = append(identities, identity)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate provider person identities: %w", err)
	}
	return identities, nil
}

const enrichmentPauseQuery = `
	SELECT rejection.failure_class FROM person_enrichment_attempts rejection
	WHERE rejection.profile_fingerprint = ? AND rejection.completed_at >= ?
	  AND rejection.failure_class IN ('credential_rejected','payment_required')
	  AND NOT EXISTS (
		SELECT 1 FROM person_enrichment_attempts recovery
		WHERE recovery.profile_fingerprint = rejection.profile_fingerprint
		  AND recovery.state IN ('succeeded','identity_rejected')
		  AND COALESCE(
			CASE WHEN rejection.failure_class = 'credential_rejected' THEN recovery.dispatch_authorized_at END,
			recovery.provider_started_at, recovery.dispatch_authorized_at, recovery.created_at
		  ) > rejection.completed_at
	  )
	ORDER BY rejection.completed_at DESC, rejection.id DESC LIMIT 1`

func (s *Store) EnrichmentPauseReason(ctx context.Context, fingerprint string, since time.Time) (personenrichment.FailureClass, error) {
	var class personenrichment.FailureClass
	err := s.db.QueryRowContext(ctx, enrichmentPauseQuery, fingerprint, since).Scan(&class)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return class, err
}

func nullStringPtr(value sql.NullString) *string {
	if !value.Valid {
		return nil
	}
	return &value.String
}
