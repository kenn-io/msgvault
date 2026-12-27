package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

const maxPersonSweepFactStateItems = 1000

var _ peoplesweep.AssemblySource = (*Store)(nil)

// LoadPersonFactState returns the provider-visible projection and
// unresolved-claim state for the exact current catalog. It leaves out every
// extracted value and claim without evidence inside scope. All component reads
// share one snapshot so a packet never combines different ledger revisions.
func (s *Store) LoadPersonFactState(
	ctx context.Context, personID int64, catalog personfacts.Catalog, scope peoplesweep.FactScope,
) (peoplesweep.PersonFactState, error) {
	if personID <= 0 {
		return peoplesweep.PersonFactState{}, ErrPersonNotFound
	}
	state := peoplesweep.PersonFactState{
		Current: []peoplesweep.ProjectedValue{}, Unresolved: []personfacts.Claim{},
	}
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var found int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM persons WHERE id = ?`, personID).Scan(&found); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrPersonNotFound
			}
			return fmt.Errorf("validate person sweep fact-state person: %w", err)
		}
		includeSensitive := slices.ContainsFunc(catalog.Targets,
			func(target personfacts.TargetDescriptor) bool { return target.Sensitive })
		expectedCatalog, err := s.buildPersonFactCatalogContext(ctx, tx, includeSensitive)
		if err != nil {
			return fmt.Errorf("build current person sweep fact-state catalog: %w", err)
		}
		if !reflect.DeepEqual(catalog, expectedCatalog) {
			return errors.New("person sweep fact-state catalog is not the exact current catalog")
		}

		for _, target := range catalog.Targets {
			projector, err := s.personFactProjectorSnapshotTx(ctx, tx, target)
			if err != nil {
				return fmt.Errorf("load person sweep fact-state target %q: %w", target.Key, err)
			}
			current, err := projector.loadCurrent(ctx, personID, target)
			if err != nil {
				return fmt.Errorf("load person sweep current projection for target %q: %w", target.Key, err)
			}
			if len(state.Current)+len(current) > maxPersonSweepFactStateItems {
				return errors.New("person sweep current projection exceeds the state limit")
			}
			for _, value := range current {
				allowed, err := s.projectionInScopeTx(ctx, tx, personID, value, scope)
				if err != nil {
					return fmt.Errorf("check source of person sweep value for target %q: %w", target.Key, err)
				}
				if !allowed {
					continue
				}
				effectiveAt := value.ActiveFrom.UTC()
				state.Current = append(state.Current, peoplesweep.ProjectedValue{
					TargetKey: target.Key, Value: append(jsontext.Value(nil), value.Normalized.JSON...),
					ValueFingerprint: value.Normalized.Fingerprint, EffectiveAt: &effectiveAt,
				})
			}

			remaining := maxPersonSweepFactStateItems - len(state.Unresolved)
			claims, err := s.loadPersonSweepUnresolvedClaimsTx(ctx, tx, personID, target, remaining, scope)
			if err != nil {
				return err
			}
			state.Unresolved = append(state.Unresolved, claims...)
		}
		return nil
	})
	if err != nil {
		return peoplesweep.PersonFactState{}, err
	}
	sort.Slice(state.Current, func(i, j int) bool {
		left, right := state.Current[i], state.Current[j]
		if left.TargetKey != right.TargetKey {
			return left.TargetKey < right.TargetKey
		}
		if left.ValueFingerprint != right.ValueFingerprint {
			return left.ValueFingerprint < right.ValueFingerprint
		}
		return left.EffectiveAt.Before(*right.EffectiveAt)
	})
	sort.Slice(state.Unresolved, func(i, j int) bool {
		return state.Unresolved[i].ClaimKey < state.Unresolved[j].ClaimKey
	})
	return state, nil
}

func (s *Store) loadPersonSweepUnresolvedClaimsTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
	target personfacts.TargetDescriptor,
	limit int,
	scope peoplesweep.FactScope,
) ([]personfacts.Claim, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+personFactClaimColumns+`
		FROM person_fact_claims c
		WHERE c.person_id = ?
		  AND c.target_kind = ? AND c.target_key = ? AND c.target_revision = ?
		  AND c.rejection_action IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM person_fact_decisions d
		      WHERE d.claim_id = c.id AND d.action IN
		          ('applied', 'superseded', 'invalid', 'identity-rejected',
		           'policy-rejected', 'conflict-rejected'))
		ORDER BY c.claim_key, c.id
		LIMIT ?`, personID, target.Kind, target.Key, target.Revision, limit+1)
	if err != nil {
		return nil, fmt.Errorf("load unresolved person sweep claims for target %q: %w", target.Key, err)
	}
	claims := make([]personfacts.Claim, 0)
	for rows.Next() {
		claim, scanErr := scanPersonFactClaim(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan unresolved person sweep claim: %w", scanErr)
		}
		claims = append(claims, claim)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("iterate unresolved person sweep claims: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close unresolved person sweep claims: %w", err)
	}
	if len(claims) > limit {
		return nil, errors.New("person sweep unresolved claims exceed the state limit")
	}
	eligibleClaims := make([]personfacts.Claim, 0, len(claims))
	for index := range claims {
		claim := &claims[index]
		generation, err := s.loadPersonFactGenerationByIDTx(ctx, tx, claim.GenerationID)
		if err != nil {
			return nil, err
		}
		if claim.PersonID != personID || generation.PersonID != personID ||
			claim.Target.Kind != target.Kind || claim.Target.Key != target.Key ||
			claim.Target.Revision != target.Revision || claim.Normalized == nil || claim.Failure != nil {
			return nil, errors.New("unresolved person sweep claim failed identity validation")
		}
		claim.Generation = generation
		claim.EvidenceIDs, err = loadPersonFactClaimEvidenceIDsTx(ctx, tx, claim.ID)
		if err != nil {
			return nil, err
		}
		if len(claim.EvidenceIDs) == 0 {
			return nil, errors.New("unresolved person sweep claim has no evidence")
		}
		var scopedEvidence int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM person_fact_claim_evidence ce
			JOIN person_fact_evidence e ON e.id = ce.evidence_id
			WHERE ce.claim_id = ? AND e.person_id = ?`, claim.ID, personID).Scan(&scopedEvidence); err != nil {
			return nil, fmt.Errorf("validate unresolved person sweep claim evidence: %w", err)
		}
		if scopedEvidence != len(claim.EvidenceIDs) {
			return nil, errors.New("unresolved person sweep claim evidence failed identity validation")
		}

		allowed, err := s.claimInScopeTx(ctx, tx, claim.ID, scope)
		if err != nil {
			return nil, err
		}
		if allowed {
			eligibleClaims = append(eligibleClaims, *claim)
		}
	}
	return eligibleClaims, nil
}

// projectionInScopeTx reports whether a current value may be disclosed. Every
// archive claim that shaped it needs supported evidence inside scope, because
// the value does not record which part of it came from which claim.
func (s *Store) projectionInScopeTx(
	ctx context.Context, tx *loggedTx, personID int64, value personfacts.CurrentProjection, scope peoplesweep.FactScope,
) (bool, error) {
	// A value the owner declared replaced whatever a claim said before. An
	// attribute row keeps the value it was created with, but a claim can change
	// the details of an employment row that enrichment created.
	if value.Declared || value.External && value.Ref.Kind != personFactProjectionKindEmployment {
		return true, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT claim_id FROM person_fact_decisions
		WHERE person_id = ? AND projection_kind = ? AND projection_row_id = ?
		  AND action = 'applied' AND claim_id IS NOT NULL ORDER BY claim_id`,
		personID, value.Ref.Kind, value.Ref.RowID)
	if err != nil {
		return false, fmt.Errorf("load claims behind person fact value: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var claimIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return false, fmt.Errorf("scan claim behind person fact value: %w", err)
		}
		claimIDs = append(claimIDs, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, fmt.Errorf("iterate claims behind person fact value: %w", err)
	}
	for _, id := range claimIDs {
		if allowed, err := s.claimInScopeTx(ctx, tx, id, scope); err != nil || !allowed {
			return false, err
		}
	}
	return len(claimIDs) > 0 || value.External, nil
}

// claimInScopeTx reports whether one piece of evidence for a claim is both still
// supported and inside scope.
func (s *Store) claimInScopeTx(
	ctx context.Context, tx *loggedTx, claimID int64, scope peoplesweep.FactScope,
) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+personFactEvidenceColumns+` FROM person_fact_evidence e
		WHERE EXISTS (SELECT 1 FROM person_fact_claim_evidence ce WHERE ce.evidence_id = e.id AND ce.claim_id = ?)`, claimID)
	if err != nil {
		return false, fmt.Errorf("load person sweep evidence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var evidence []personfacts.Evidence
	for rows.Next() {
		e, err := scanPersonFactEvidence(rows)
		if err != nil {
			return false, err
		}
		evidence = append(evidence, e)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return false, fmt.Errorf("iterate person sweep evidence: %w", err)
	}
	if err := s.hydratePersonFactEvidenceStatusTx(ctx, tx, evidence); err != nil {
		return false, err
	}
	return slices.ContainsFunc(evidence, func(e personfacts.Evidence) bool {
		return e.Supported && scope.Allows(e.Input)
	}), nil
}
