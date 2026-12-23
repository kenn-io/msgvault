package store

import (
	"context"
	"fmt"
	"slices"
	"time"
)

var directoryParticipantLookupBatchSize = 1000

// DirectoryPeopleForParticipantsAtContext resolves a batch of observed
// participant IDs to the durable Directory summaries that cover them, with
// cadence evaluated at the supplied instant. The lookup is cluster-safe
// because person_participants is populated for every member of a promoted
// identity cluster and enforces UNIQUE(participant_id). It returns one summary
// per bound participant and omits unsaved participants.
func (s *Store) DirectoryPeopleForParticipantsAtContext(
	ctx context.Context, participantIDs []int64, evaluatedAt time.Time,
) (map[int64]DirectoryPersonSummary, error) {
	if evaluatedAt.IsZero() {
		evaluatedAt = time.Now().UTC()
	} else {
		evaluatedAt = evaluatedAt.UTC()
	}
	ids := uniquePositiveIDs(participantIDs)
	result := make(map[int64]DirectoryPersonSummary)
	if len(ids) == 0 {
		return result, nil
	}

	batchSize := directoryParticipantLookupBatchSize
	err := s.withFreshDirectorySnapshotContext(ctx, func(tx *loggedTx) error {
		personIDs := make([]int64, 0, len(ids))
		participantsByPerson := make(map[int64][]int64)
		seenPersons := make(map[int64]struct{})
		for idBatch := range slices.Chunk(ids, batchSize) {
			placeholders, args := sortedIDPlaceholders(idBatch)
			rows, err := tx.QueryContext(ctx, `SELECT participant_id, person_id
				FROM person_participants
				WHERE participant_id IN (`+placeholders+`)
				ORDER BY participant_id, person_id`, args...)
			if err != nil {
				return fmt.Errorf("resolve directory people for participants: %w", err)
			}
			for rows.Next() {
				var participantID, personID int64
				if err := rows.Scan(&participantID, &personID); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan directory person binding: %w", err)
				}
				participantsByPerson[personID] = append(participantsByPerson[personID], participantID)
				if _, seen := seenPersons[personID]; !seen {
					seenPersons[personID] = struct{}{}
					personIDs = append(personIDs, personID)
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate directory person bindings: %w", err)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("close directory person bindings: %w", err)
			}
		}
		if len(personIDs) == 0 {
			return nil
		}
		slices.Sort(personIDs)
		candidates := make([]directoryPersonCandidate, len(personIDs))
		for i, personID := range personIDs {
			candidates[i].summary.ID = personID
		}
		for candidateBatch := range slices.Chunk(candidates, batchSize) {
			if err := s.hydrateDirectoryPeopleTx(ctx, tx, candidateBatch); err != nil {
				return err
			}
		}
		if err := s.hydrateDirectoryCadenceTx(ctx, tx, candidates, evaluatedAt); err != nil {
			return err
		}
		byPerson := make(map[int64]DirectoryPersonSummary, len(candidates))
		for _, candidate := range candidates {
			byPerson[candidate.summary.ID] = candidate.summary
		}
		for personID, members := range participantsByPerson {
			summary, ok := byPerson[personID]
			if !ok {
				return fmt.Errorf("directory person %d disappeared during hydration", personID)
			}
			for _, participantID := range members {
				result[participantID] = summary
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// SharedProfileParticipantsContext returns those participantIDs whose saved
// person is also bound to a participant outside their identity cluster, so
// People lists that one profile on more than one row.
func (s *Store) SharedProfileParticipantsContext(
	ctx context.Context, participantIDs []int64,
) (map[int64]bool, error) {
	shared := make(map[int64]bool)
	ids := uniquePositiveIDs(participantIDs)
	if len(ids) == 0 {
		return shared, nil
	}
	clusters, err := s.ParticipantClusters(ctx)
	if err != nil {
		return nil, fmt.Errorf("load identity clusters: %w", err)
	}
	cluster := func(id int64) int64 {
		if canonical, ok := clusters[id]; ok {
			return canonical
		}
		return id
	}
	for idBatch := range slices.Chunk(ids, directoryParticipantLookupBatchSize) {
		placeholders, args := sortedIDPlaceholders(idBatch)
		rows, err := s.db.QueryContext(ctx, `SELECT mine.participant_id, other.participant_id
			FROM person_participants mine
			JOIN person_participants other ON other.person_id = mine.person_id
			WHERE mine.participant_id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("find shared saved profiles: %w", err)
		}
		for rows.Next() {
			var mine, other int64
			if err := rows.Scan(&mine, &other); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("scan shared saved profile: %w", err)
			}
			if cluster(mine) != cluster(other) {
				shared[mine] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("iterate shared saved profiles: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("close shared saved profiles: %w", err)
		}
	}
	return shared, nil
}

func uniquePositiveIDs(values []int64) []int64 {
	seen := make(map[int64]struct{}, len(values))
	ids := make([]int64, 0, len(values))
	for _, value := range values {
		if value <= 0 {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		ids = append(ids, value)
	}
	slices.Sort(ids)
	return ids
}
