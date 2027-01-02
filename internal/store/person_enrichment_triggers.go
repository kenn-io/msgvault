package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/store/providerconsent"
)

func (s *Store) publishPersonEnrichmentTx(
	ctx context.Context, tx *loggedTx, personID int64,
	kind personenrichment.TriggerKind, generation string, dueAt time.Time,
) error {
	mask, err := ledger.TriggerMask(kind)
	if err != nil {
		return err
	}
	if personID <= 0 || strings.TrimSpace(generation) == "" || dueAt.IsZero() {
		return errors.New("person enrichment publication is invalid")
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO person_enrichment_work
			(person_id, profile_fingerprint, trigger_mask, trigger_generation, due_at)
		SELECT ?, c.fingerprint, ?, ?, ?
		FROM `+providerconsent.ActiveSQL(providerconsent.PersonEnrichment)+` c
		JOIN person_tracking pt ON pt.person_id = ?
		WHERE 1 = 1`+ledger.WorkConflictClause,
		personID, mask, strings.TrimSpace(generation), dueAt.UTC(), personID)
	if err != nil {
		return fmt.Errorf("publish authorized person enrichment work: %w", err)
	}
	return nil
}

func (s *Store) publishPersonIdentityEnrichmentTx(
	ctx context.Context, tx *loggedTx, personIDs ...int64,
) error {
	for _, personID := range sortedUniqueInt64s(personIDs...) {
		var revision int64
		if err := tx.QueryRowContext(ctx,
			`SELECT revision FROM persons WHERE id = ?`, personID).Scan(&revision); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return fmt.Errorf("read person enrichment identity generation: %w", err)
		}
		if err := s.publishPersonEnrichmentTx(ctx, tx, personID,
			personenrichment.TriggerIdentity, "revision:"+strconv.FormatInt(revision, 10),
			s.personEnrichmentTime()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) invalidateCurrentEmploymentPersonEnrichmentTx(
	ctx context.Context, tx *loggedTx, organizationIDs ...int64,
) error {
	placeholders, args := sortedIDPlaceholders(organizationIDs)
	if placeholders == "" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT person_id FROM employments
		WHERE organization_id IN (`+placeholders+`) AND `+s.dialect.BoolTrueExpr("is_current")+`
		GROUP BY person_id ORDER BY person_id`, args...)
	if err != nil {
		return fmt.Errorf("list current employees for enrichment invalidation: %w", err)
	}
	personIDs := make([]int64, 0)
	for rows.Next() {
		var personID int64
		if err := rows.Scan(&personID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan current employee for enrichment invalidation: %w", err)
		}
		personIDs = append(personIDs, personID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate current employees for enrichment invalidation: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close current employees for enrichment invalidation: %w", err)
	}
	if err := s.bumpAuthorizedPersonEnrichmentRevisionsTx(ctx, tx, personIDs...); err != nil {
		return err
	}
	return s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, personIDs...)
}

func (s *Store) invalidatePersonEnrichmentIdentitiesTx(
	ctx context.Context, tx *loggedTx, personIDs ...int64,
) error {
	return s.invalidatePersonEnrichmentIdentitiesWithRevisionTx(
		ctx, tx, true, personIDs...)
}

func (s *Store) invalidatePersonEnrichmentIdentitiesAfterRevisionTx(
	ctx context.Context, tx *loggedTx, personIDs ...int64,
) error {
	return s.invalidatePersonEnrichmentIdentitiesWithRevisionTx(
		ctx, tx, false, personIDs...)
}

func (s *Store) invalidateParticipantPersonEnrichmentTx(
	ctx context.Context, tx *loggedTx, participantIDs ...int64,
) error {
	personIDs, err := personIDsForParticipantsTx(ctx, tx, participantIDs)
	if err != nil {
		return err
	}
	return s.invalidatePersonEnrichmentIdentitiesTx(ctx, tx, personIDs...)
}

func (s *Store) invalidatePersonEnrichmentIdentitiesWithRevisionTx(
	ctx context.Context, tx *loggedTx, bumpAuthorized bool, personIDs ...int64,
) error {
	for _, personID := range sortedUniqueInt64s(personIDs...) {
		if s.enrichmentHooks.Tx != nil {
			s.enrichmentHooks.Tx("invalidation_before_person_lock")
		}
		if bumpAuthorized {
			authorized, err := s.personEnrichmentAuthorizedTx(ctx, tx, personID)
			if err != nil {
				return err
			}
			if authorized {
				if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
					return err
				}
			}
		}
		if s.enrichmentHooks.Tx != nil {
			s.enrichmentHooks.Tx("invalidation_person_locked")
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM person_enrichment_provider_identities WHERE person_id = ?`, personID); err != nil {
			return fmt.Errorf("invalidate person enrichment provider identities: %w", err)
		}
		if err := ledger.ForceInvalidate(ctx, s.coreTx(tx), s.personEnrichmentTime, personID); err != nil {
			return err
		}
	}
	return s.publishPersonIdentityEnrichmentTx(ctx, tx, personIDs...)
}

// personEnrichmentAuthorizedSQL is true for a person who is tracked while an
// enrichment consent is active; personID is a column or placeholder.
func personEnrichmentAuthorizedSQL(personID string) string {
	return `EXISTS (SELECT 1 FROM person_tracking tracked
		CROSS JOIN ` + providerconsent.ActiveSQL(providerconsent.PersonEnrichment) + ` consent
		WHERE tracked.person_id = ` + personID + `)`
}

func (s *Store) personEnrichmentAuthorizedTx(
	ctx context.Context, tx *loggedTx, personID int64,
) (bool, error) {
	var authorized bool
	if err := tx.QueryRowContext(ctx, `SELECT `+personEnrichmentAuthorizedSQL("?"), personID).Scan(&authorized); err != nil {
		return false, fmt.Errorf("read person enrichment authorization: %w", err)
	}
	return authorized, nil
}

func (s *Store) bumpAuthorizedPersonEnrichmentRevisionsTx(
	ctx context.Context, tx *loggedTx, personIDs ...int64,
) error {
	authorizedIDs := make([]int64, 0, len(personIDs))
	for _, personID := range sortedUniqueInt64s(personIDs...) {
		authorized, err := s.personEnrichmentAuthorizedTx(ctx, tx, personID)
		if err != nil {
			return err
		}
		if authorized {
			authorizedIDs = append(authorizedIDs, personID)
		}
	}
	return s.bumpPersonRecordRevisionsTx(ctx, tx, authorizedIDs...)
}
