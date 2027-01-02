package enrichment

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/store/providerconsent"
)

// EnqueuePersonEnrichmentContext publishes work only while the person remains
// tracked and the exact provider policy still has active consent.
func (s *Store) EnqueuePersonEnrichmentContext(
	ctx context.Context, input ledger.TriggerInput,
) error {
	return s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		return s.enqueuePersonEnrichmentTx(ctx, tx, input)
	})
}

func (s *Store) enqueuePersonEnrichmentTx(
	ctx context.Context, tx dbcore.BoundTx, input ledger.TriggerInput,
) error {
	if err := ledger.ValidateTrigger(input); err != nil {
		return err
	}
	var authorized bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM person_tracking pt
			JOIN `+providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+` c ON c.fingerprint = ?
			WHERE pt.person_id = ?
		)`, input.ProfileFingerprint, input.PersonID).Scan(&authorized); err != nil {
		return fmt.Errorf("authorize person enrichment trigger: %w", err)
	}
	if !authorized {
		return nil
	}
	return ledger.PutWork(ctx, tx, input)
}

// EnqueueDuePersonEnrichmentContext repairs bounded missing work. Existing
// refresh rows keep their database-owned due times; the cron schedule only
// wakes this scan.
func (s *Store) EnqueueDuePersonEnrichmentContext(
	ctx context.Context, now time.Time, limit int, activeFingerprints []string,
) (int, error) {
	if now.IsZero() || limit < 1 || limit > 200 {
		return 0, errors.New("person enrichment catch-up requires a time and limit from 1 to 200")
	}
	seen := make(map[string]struct{}, len(activeFingerprints))
	profileArgs := make([]any, 0, len(activeFingerprints))
	for _, fingerprint := range activeFingerprints {
		if !dbcore.ValidLowerSHA256(fingerprint) {
			return 0, errors.New("active person enrichment profile fingerprint is invalid")
		}
		if _, duplicate := seen[fingerprint]; duplicate {
			continue
		}
		seen[fingerprint] = struct{}{}
		profileArgs = append(profileArgs, fingerprint)
	}
	if len(profileArgs) == 0 {
		return 0, nil
	}
	profilePlaceholders := strings.TrimSuffix(strings.Repeat("?,", len(profileArgs)), ",")
	now = now.UTC()
	count := 0
	err := s.owner.WriteOnce(ctx, func(tx dbcore.BoundTx) error {
		if err := ledger.LockAuthority(ctx, tx); err != nil {
			return err
		}
		expiryMask, err := ledger.TriggerMask(personenrichment.TriggerExpiry)
		if err != nil {
			return err
		}
		expiredArgs := append([]any(nil), profileArgs...)
		expiredArgs = append(expiredArgs, now, expiryMask, now, limit)
		// A lookup started after a claim expired consumes that expiry even when
		// manual or identity work won trigger coalescing. The attempt that
		// produced the claim cannot consume its own expiry.
		expiredRows, err := tx.QueryContext(ctx, `
			SELECT c.person_id, g.provider_policy_fingerprint, MAX(c.id)
			FROM person_fact_claims c
			JOIN person_fact_generations g ON g.id = c.generation_id
			JOIN person_tracking pt ON pt.person_id = c.person_id
			JOIN `+providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+` consent
			  ON consent.fingerprint = g.provider_policy_fingerprint
			LEFT JOIN person_enrichment_work w
			  ON w.person_id = c.person_id
			 AND w.profile_fingerprint = g.provider_policy_fingerprint
			WHERE c.origin = 'enrichment'
			  AND g.provider_policy_fingerprint IN (`+profilePlaceholders+`)
			  AND c.valid_until IS NOT NULL
			  AND c.valid_until <= ?
			  AND NOT EXISTS (
				SELECT 1 FROM person_enrichment_attempts attempted
				WHERE attempted.person_id = c.person_id
				  AND attempted.profile_fingerprint = g.provider_policy_fingerprint
				  AND attempted.created_at >= c.valid_until
				  AND attempted.created_at >= g.resolved_at
				  AND (attempted.fact_generation_key IS NULL
				       OR attempted.fact_generation_key <> g.generation_key)
			  )
			  AND NOT EXISTS (
				SELECT 1 FROM person_fact_generations newer
				WHERE newer.person_id = g.person_id
				  AND newer.provider_policy_fingerprint = g.provider_policy_fingerprint
				  AND newer.id > g.id
			  )
			  AND (w.person_id IS NULL OR (w.trigger_mask & ?) = 0 OR w.due_at > ?)
			GROUP BY c.person_id, g.provider_policy_fingerprint
			ORDER BY c.person_id, g.provider_policy_fingerprint
			LIMIT ?`, expiredArgs...)
		if err != nil {
			return fmt.Errorf("list expired person enrichment claims: %w", err)
		}
		type expiredWork struct {
			personID    int64
			fingerprint string
			claimID     int64
		}
		expired := make([]expiredWork, 0, limit)
		for expiredRows.Next() {
			var item expiredWork
			if err := expiredRows.Scan(&item.personID, &item.fingerprint, &item.claimID); err != nil {
				_ = expiredRows.Close()
				return fmt.Errorf("scan expired person enrichment claim: %w", err)
			}
			expired = append(expired, item)
		}
		if err := expiredRows.Err(); err != nil {
			_ = expiredRows.Close()
			return fmt.Errorf("iterate expired person enrichment claims: %w", err)
		}
		if err := expiredRows.Close(); err != nil {
			return fmt.Errorf("close expired person enrichment claims: %w", err)
		}
		for _, item := range expired {
			if err := ledger.PutWork(ctx, tx, ledger.TriggerInput{
				PersonID: item.personID, ProfileFingerprint: item.fingerprint,
				Kind:       personenrichment.TriggerExpiry,
				Generation: "claim:" + strconv.FormatInt(item.claimID, 10), DueAt: now,
			}); err != nil {
				return err
			}
			count++
		}
		if count == limit {
			return nil
		}
		missingArgs := append([]any(nil), profileArgs...)
		var due []string
		for fingerprint := range seen {
			policy, err := loadPersonEnrichmentBudgetPolicyTx(ctx, tx, fingerprint)
			if err != nil {
				return err
			}
			due = append(due, "(a.profile_fingerprint = ? AND a.completed_at <= ?)")
			missingArgs = append(missingArgs, fingerprint, now.Add(-time.Duration(policy.RefreshInterval)))
		}
		missingArgs = append(missingArgs, limit-count)
		rows, err := tx.QueryContext(ctx, `
			SELECT pt.person_id, c.fingerprint, p.revision, COALESCE(a.id,0)
			FROM person_tracking pt
			JOIN persons p ON p.id = pt.person_id
			CROSS JOIN `+providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+` c
			LEFT JOIN person_enrichment_work w
			  ON w.person_id = pt.person_id
			 AND w.profile_fingerprint = c.fingerprint
			LEFT JOIN person_enrichment_attempts a ON a.id=(
 SELECT MAX(attempted.id) FROM person_enrichment_attempts attempted
 WHERE attempted.person_id=pt.person_id AND attempted.profile_fingerprint=c.fingerprint AND attempted.person_revision=p.revision)
 WHERE c.fingerprint IN (`+profilePlaceholders+`)
 AND w.person_id IS NULL
 AND (a.id IS NULL OR a.failure_class IN ('credential_rejected','payment_required')
 OR (a.state IN ('terminal','uncertain_start','identity_rejected')
 AND a.failure_class NOT IN ('policy','suppressed','missing_identity')
 AND (`+strings.Join(due, " OR ")+`)))
 ORDER BY pt.person_id, c.fingerprint
			LIMIT ?`, missingArgs...)
		if err != nil {
			return fmt.Errorf("list missing person enrichment work: %w", err)
		}
		type missingWork struct {
			personID            int64
			fingerprint         string
			revision, attemptID int64
		}
		missing := make([]missingWork, 0, limit-count)
		for rows.Next() {
			var item missingWork
			if err := rows.Scan(&item.personID, &item.fingerprint, &item.revision, &item.attemptID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan missing person enrichment work: %w", err)
			}
			missing = append(missing, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate missing person enrichment work: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close missing person enrichment work: %w", err)
		}
		if s.runtime.Hooks.Tx != nil {
			s.runtime.Hooks.Tx("catch_up_missing_snapshotted")
		}
		for _, item := range missing {
			kind, generation := personenrichment.TriggerTracked, "revision:"+strconv.FormatInt(item.revision, 10)
			if item.attemptID != 0 {
				kind, generation = personenrichment.TriggerRefresh, "retry:"+strconv.FormatInt(item.attemptID, 10)
			}
			if err := ledger.PutWork(ctx, tx, ledger.TriggerInput{
				PersonID: item.personID, ProfileFingerprint: item.fingerprint,
				Kind: kind, Generation: generation, DueAt: now,
			}); err != nil {
				return err
			}
			count++
		}
		return nil
	})
	return count, err
}

func (s *Store) cancelPersonEnrichmentTx(
	ctx context.Context, tx dbcore.BoundTx, personID int64, fingerprint string,
) error {
	// Revoking consent takes effect immediately: cancel all unleased or
	// expired-lease work so no further lookups start, remove any leased work
	// that has not begun an attempt yet, and stamp actively-leased in-flight
	// attempts with failure_class='policy' so they are permanently invalidated
	// and discarded on dispatch/poll/schedule/commit even if consent is later
	// re-granted for the same policy fingerprint.
	where := "person_id = ?"
	args := []any{personID}
	if fingerprint != "" {
		where += " AND profile_fingerprint = ?"
		args = append(args, fingerprint)
	}
	// Lock person_enrichment_work before person_enrichment_attempts to match
	// RenewLease and other lease holders and avoid PostgreSQL deadlocks.
	workRows, err := tx.QueryContext(ctx, `SELECT profile_fingerprint
		FROM person_enrichment_work WHERE `+where+`
		ORDER BY profile_fingerprint`+tx.SelectForUpdate(), args...)
	if err != nil {
		return fmt.Errorf("lock canceled person enrichment work: %w", err)
	}
	for workRows.Next() {
		var lockedFingerprint string
		if err := workRows.Scan(&lockedFingerprint); err != nil {
			_ = workRows.Close()
			return fmt.Errorf("scan canceled person enrichment work: %w", err)
		}
	}
	if err := workRows.Err(); err != nil {
		_ = workRows.Close()
		return fmt.Errorf("iterate canceled person enrichment work: %w", err)
	}
	if err := workRows.Close(); err != nil {
		return fmt.Errorf("close canceled person enrichment work: %w", err)
	}
	now := s.runtime.Now()
	cancelableWhere := where + " AND (lease_owner IS NULL OR lease_until <= ?)"
	cancelableArgs := append(append([]any(nil), args...), now)
	attemptRows, err := tx.QueryContext(ctx, `SELECT id FROM person_enrichment_attempts
		WHERE state IN ('queued','starting','pending','retry_wait','uncertain_start') AND `+cancelableWhere+`
		ORDER BY id`+tx.SelectForUpdate(),
		cancelableArgs...)
	if err != nil {
		return fmt.Errorf("list canceled person enrichment attempts: %w", err)
	}
	attemptIDs := make([]int64, 0)
	for attemptRows.Next() {
		var attemptID int64
		if err := attemptRows.Scan(&attemptID); err != nil {
			_ = attemptRows.Close()
			return fmt.Errorf("scan canceled person enrichment attempt: %w", err)
		}
		attemptIDs = append(attemptIDs, attemptID)
	}
	if err := attemptRows.Err(); err != nil {
		_ = attemptRows.Close()
		return fmt.Errorf("iterate canceled person enrichment attempts: %w", err)
	}
	if err := attemptRows.Close(); err != nil {
		return fmt.Errorf("close canceled person enrichment attempts: %w", err)
	}
	for _, attemptID := range attemptIDs {
		if _, err := ledger.ReconcileCost(
			ctx, tx, attemptID, personenrichment.Cost{}, true,
			now); err != nil {
			return fmt.Errorf("reconcile canceled person enrichment attempt: %w", err)
		}
	}
	terminalArgs := append([]any{now, string(personenrichment.FailurePolicy)}, cancelableArgs...)
	if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
		SET state = 'terminal', completed_at = ?, failure_class = ?,
		    next_action_at = NULL, lease_owner = NULL, lease_until = NULL
		WHERE state IN ('queued','starting','pending','retry_wait','uncertain_start') AND `+cancelableWhere,
		terminalArgs...); err != nil {
		return fmt.Errorf("cancel person enrichment attempts: %w", err)
	}
	activeRevokeArgs := append([]any{string(personenrichment.FailurePolicy)}, append(append([]any(nil), args...), now)...)
	if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_attempts
		SET failure_class = ?
		WHERE state IN ('queued','starting','pending','retry_wait','uncertain_start') AND `+where+`
		  AND lease_owner IS NOT NULL AND lease_until > ?`,
		activeRevokeArgs...); err != nil {
		return fmt.Errorf("mark active person enrichment attempts revoked: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM person_enrichment_work WHERE `+cancelableWhere,
		cancelableArgs...); err != nil {
		return fmt.Errorf("cancel person enrichment work: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_enrichment_work
		SET has_fresh_trigger = FALSE
		WHERE `+where+` AND lease_owner IS NOT NULL AND lease_until > ?`,
		cancelableArgs...); err != nil {
		return fmt.Errorf("clear fresh trigger on revoked active person enrichment work: %w", err)
	}
	return nil
}
