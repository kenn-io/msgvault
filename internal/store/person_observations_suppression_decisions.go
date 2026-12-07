package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/personobs"
)

// An active suppression row holds the latest decision in its own columns and
// the latest earlier decision for every other target of the same content key in
// prior_decisions. The payload holds only hash-keyed metadata, never content.
// Clearing or re-adding ends the row, so a new row starts without old targets.
const observationPriorDecisionsVersion = 1

var errObservationPriorDecisionsVersion = errors.New("unsupported observation prior decisions version")

type observationSuppressionDecision struct {
	ObservationID int64     `json:"observation_id"`
	Reason        string    `json:"reason"`
	Actor         string    `json:"actor"`
	RejectedAt    time.Time `json:"rejected_at"`
}

type observationPriorDecisions struct {
	Version   int                              `json:"v"`
	Decisions []observationSuppressionDecision `json:"decisions"`
}

// observationSuppressionDecisions is one row's head decision plus earlier targets.
// A zero head ObservationID means the row has no decision target.
type observationSuppressionDecisions struct {
	id    int64
	head  observationSuppressionDecision
	prior []observationSuppressionDecision
}

func (d observationSuppressionDecisions) all() []observationSuppressionDecision {
	result := slices.Clone(d.prior)
	if d.head.ObservationID != 0 {
		result = append(result, d.head)
	}
	return result
}

// decodeObservationPriorDecisions reads the payload; absent means no earlier
// targets and an unknown version fails closed.
func decodeObservationPriorDecisions(raw string) ([]observationSuppressionDecision, error) {
	if raw == "" {
		return nil, nil
	}
	var payload observationPriorDecisions
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, fmt.Errorf("%w: decode observation prior decisions: %w", ErrPersonMergeSnapshotCorrupt, err)
	}
	if payload.Version != observationPriorDecisionsVersion {
		return nil, fmt.Errorf("%w: %d", errObservationPriorDecisionsVersion, payload.Version)
	}
	return payload.Decisions, nil
}

func encodeObservationPriorDecisions(decisions []observationSuppressionDecision) (sql.NullString, error) {
	if len(decisions) == 0 {
		return sql.NullString{}, nil
	}
	raw, err := json.Marshal(observationPriorDecisions{Version: observationPriorDecisionsVersion, Decisions: decisions})
	if err != nil {
		return sql.NullString{}, fmt.Errorf("encode observation prior decisions: %w", err)
	}
	return sql.NullString{String: string(raw), Valid: true}, nil
}

// latestObservationDecisions keeps the newest decision per target. The later
// entry wins a tie and entries stay in input order, so callers list the head last.
func latestObservationDecisions(decisions []observationSuppressionDecision) []observationSuppressionDecision {
	latest := make(map[int64]int, len(decisions))
	for i, decision := range decisions {
		if j, ok := latest[decision.ObservationID]; !ok || !decision.RejectedAt.Before(decisions[j].RejectedAt) {
			latest[decision.ObservationID] = i
		}
	}
	result := make([]observationSuppressionDecision, 0, len(latest))
	for i, decision := range decisions {
		if latest[decision.ObservationID] == i {
			result = append(result, decision)
		}
	}
	return result
}

// splitObservationSideDecisions picks the newest decision as the side's head and
// keeps the rest for a later nested split. A stable sort keeps input order on ties.
func splitObservationSideDecisions(decisions []observationSuppressionDecision) observationSuppressionDecisions {
	decisions = latestObservationDecisions(decisions)
	if len(decisions) == 0 {
		return observationSuppressionDecisions{}
	}
	slices.SortStableFunc(decisions, func(left, right observationSuppressionDecision) int {
		return left.RejectedAt.Compare(right.RejectedAt)
	})
	last := len(decisions) - 1
	return observationSuppressionDecisions{head: decisions[last], prior: decisions[:last:last]}
}

// loadObservationSuppressionDecisionsTx reads one row selected by where.
func loadObservationSuppressionDecisionsTx(ctx context.Context, tx *loggedTx, where string, args ...any) (observationSuppressionDecisions, error) {
	var result observationSuppressionDecisions
	var observationID sql.NullInt64
	var rejected requiredTimestamp
	var raw sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id,decision_observation_id,reason,actor,rejected_at,prior_decisions
		FROM person_observation_suppressions WHERE `+where, args...).Scan(
		&result.id, &observationID, &result.head.Reason, &result.head.Actor, &rejected, &raw)
	if err != nil {
		return result, err
	}
	result.head.ObservationID = observationID.Int64
	result.head.RejectedAt = rejected.Time.UTC()
	result.prior, err = decodeObservationPriorDecisions(raw.String)
	return result, err
}

func writeObservationSuppressionDecisionsTx(ctx context.Context, tx *loggedTx, id int64, head observationSuppressionDecision, prior []observationSuppressionDecision) error {
	payload, err := encodeObservationPriorDecisions(prior)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE person_observation_suppressions
		SET reason=?,actor=?,rejected_at=?,decision_observation_id=?,prior_decisions=? WHERE id=?`,
		head.Reason, head.Actor, head.RejectedAt, sql.NullInt64{Int64: head.ObservationID, Valid: head.ObservationID != 0}, payload, id)
	return err
}

func insertObservationSuppressionDecisionsTx(ctx context.Context, tx *loggedTx, personID int64, contentKey string, head observationSuppressionDecision, prior []observationSuppressionDecision) error {
	payload, err := encodeObservationPriorDecisions(prior)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO person_observation_suppressions
		(person_id,content_key,reason,actor,rejected_at,decision_observation_id,prior_decisions) VALUES(?,?,?,?,?,?,?)`,
		personID, contentKey, head.Reason, head.Actor, head.RejectedAt, head.ObservationID, payload)
	return err
}

// upsertObservationSuppressionTx records an owner reject or forget. A repeat on
// one target replaces its metadata; another target keeps the old head as prior.
func (s *Store) upsertObservationSuppressionTx(ctx context.Context, tx *loggedTx, current personobs.Observation, reason, actor string) error {
	head := observationSuppressionDecision{ObservationID: current.ID, Reason: reason, Actor: actor, RejectedAt: time.Now().UTC()}
	active, err := loadObservationSuppressionDecisionsTx(ctx, tx, `person_id=? AND content_key=? AND cleared_at IS NULL`, current.PersonID, current.ContentKey)
	if errors.Is(err, sql.ErrNoRows) {
		return insertObservationSuppressionDecisionsTx(ctx, tx, current.PersonID, current.ContentKey, head, nil)
	}
	if err != nil {
		return err
	}
	prior := latestObservationDecisions(slices.DeleteFunc(active.all(), func(d observationSuppressionDecision) bool {
		return d.ObservationID == current.ID
	}))
	return writeObservationSuppressionDecisionsTx(ctx, tx, active.id, head, prior)
}

// foldCollidingObservationSuppressionsTx keeps the surviving active row after a
// merge key collision. The winner owns the head; every other target from both
// rows stays reachable as a prior decision.
func (s *Store) foldCollidingObservationSuppressionsTx(ctx context.Context, tx *loggedTx, keptID, absorbedID int64, absorbedWins bool) error {
	kept, err := loadObservationSuppressionDecisionsTx(ctx, tx, `id=?`, keptID)
	if err != nil {
		return err
	}
	absorbed, err := loadObservationSuppressionDecisionsTx(ctx, tx, `id=?`, absorbedID)
	if err != nil {
		return err
	}
	winner, loser := kept, absorbed
	if absorbedWins {
		winner, loser = absorbed, kept
	}
	prior := latestObservationDecisions(slices.DeleteFunc(append(loser.all(), winner.prior...), func(d observationSuppressionDecision) bool {
		return d.ObservationID == winner.head.ObservationID
	}))
	return writeObservationSuppressionDecisionsTx(ctx, tx, keptID, winner.head, prior)
}

// observationSuppressionRowTargets lists every target a snapshot row decided.
func observationSuppressionRowTargets(row personMergeSnapshotRow) ([]int64, error) {
	prior, err := decodeObservationPriorDecisions(personSplitSnapshotRowText(row, "prior_decisions"))
	if err != nil {
		return nil, err
	}
	ids := []int64{}
	if id := personSplitSnapshotRowInteger(row, "decision_observation_id"); id != 0 {
		ids = append(ids, id)
	}
	for _, decision := range prior {
		ids = append(ids, decision.ObservationID)
	}
	return ids, nil
}

// partitionObservationDecisions assigns each target to the side its observation
// came from. The side holding the active head keeps it, whatever the persisted
// timestamps; the other side keeps its newest decision as head.
func partitionObservationDecisions(head observationSuppressionDecision, prior []observationSuppressionDecision, absorbedIDs map[int64]bool) (survivor, absorbed observationSuppressionDecisions) {
	var survivorSide, absorbedSide []observationSuppressionDecision
	for _, decision := range prior {
		if absorbedIDs[decision.ObservationID] {
			absorbedSide = append(absorbedSide, decision)
		} else {
			survivorSide = append(survivorSide, decision)
		}
	}
	survivor, absorbed = splitObservationSideDecisions(survivorSide), splitObservationSideDecisions(absorbedSide)
	if head.ObservationID == 0 {
		return survivor, absorbed
	}
	side := &survivor
	if absorbedIDs[head.ObservationID] {
		side = &absorbed
	}
	*side = observationSuppressionDecisions{head: head, prior: latestObservationDecisions(side.all())}
	return survivor, absorbed
}

// restoreObservationSideDecisionsTx writes each side's decisions after the
// generic restore. It skips rows without earlier targets, which the existing
// single-decision restore already handles.
func (s *Store) restoreObservationSideDecisionsTx(ctx context.Context, tx *loggedTx, sourceID, newPersonID int64, decision personMergeObservationSuppressionDecision) error {
	for _, side := range []struct {
		personID  int64
		decisions observationSuppressionDecisions
	}{{sourceID, decision.survivorDecisions}, {newPersonID, decision.absorbedDecisions}} {
		if side.decisions.head.ObservationID == 0 {
			continue
		}
		active, err := loadObservationSuppressionDecisionsTx(ctx, tx, `person_id=? AND content_key=? AND cleared_at IS NULL`, side.personID, decision.contentKey)
		if errors.Is(err, sql.ErrNoRows) {
			if err := insertObservationSuppressionDecisionsTx(ctx, tx, side.personID, decision.contentKey, side.decisions.head, side.decisions.prior); err != nil {
				return fmt.Errorf("restore split observation decisions: %w", err)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("find split observation decisions: %w", err)
		}
		if err := writeObservationSuppressionDecisionsTx(ctx, tx, active.id, side.decisions.head, side.decisions.prior); err != nil {
			return fmt.Errorf("restore split observation decisions: %w", err)
		}
	}
	return nil
}
