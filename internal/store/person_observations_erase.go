package store

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/peoplesweep"
)

// eraseDeletedObservationQuotesTx extends evidence erasure to the quote copies
// observations keep: retained citations hold a copy of the evidence they cite,
// and reinforcement events record the quotes that reinforced a statement. It
// runs before the evidence excerpts are cleared, because the quotes of linked
// citations are read from those excerpts. Statements, citation metadata, and
// event history stay; only message text goes.
func (s *Store) eraseDeletedObservationQuotesTx(
	ctx context.Context, q ConversationPolicyTx, erasedEvidenceIDs []int64,
) error {
	exists, err := s.tableExistsTx(ctx, q, personObservationsTableName)
	if err != nil || !exists {
		return err
	}
	// Reinforcement events keep bare quotes, which may be any span of the
	// evidence they came from, so every quote found in an erased excerpt goes.
	dropped := map[int64][]string{}
	drop := func(observationID int64, excerpt string) {
		if excerpt != "" && !slices.Contains(dropped[observationID], excerpt) {
			dropped[observationID] = append(dropped[observationID], excerpt)
		}
	}
	for chunk := range slices.Chunk(erasedEvidenceIDs, personFactEvidenceEraseChunk) {
		if err := s.collectErasedLinkedObservationQuotesTx(ctx, q, chunk, drop); err != nil {
			return err
		}
	}
	if err := s.eraseDeletedRetainedObservationCitationsTx(ctx, q, drop); err != nil {
		return err
	}
	observationIDs := make([]int64, 0, len(dropped))
	for id := range dropped {
		observationIDs = append(observationIDs, id)
	}
	slices.Sort(observationIDs)
	for _, id := range observationIDs {
		if err := s.dropObservationEventQuotesTx(ctx, q, id, dropped[id]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) tableExistsTx(ctx context.Context, q ConversationPolicyTx, table string) (bool, error) {
	query := `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name=?)`
	if s.IsPostgreSQL() {
		query = `SELECT to_regclass(?) IS NOT NULL`
	}
	var exists bool
	if err := q.QueryRowContext(ctx, s.dialect.Rebind(query), table).Scan(&exists); err != nil {
		return false, fmt.Errorf("inspect %s table: %w", table, err)
	}
	return exists, nil
}

// collectErasedLinkedObservationQuotesTx reports the excerpt of each evidence
// row about to be erased, for every observation that cites it.
func (s *Store) collectErasedLinkedObservationQuotesTx(
	ctx context.Context, q ConversationPolicyTx, evidenceIDs []int64, drop func(int64, string),
) error {
	rows, err := q.QueryContext(ctx, s.dialect.Rebind(`
		SELECT c.observation_id, e.excerpt
		FROM person_observation_evidence c
		JOIN person_fact_evidence e ON e.id = c.evidence_id
		WHERE c.evidence_id IN (`+placeholders(len(evidenceIDs))+`)`), int64sToAny(evidenceIDs)...)
	if err != nil {
		return fmt.Errorf("list erased observation citations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var observationID int64
		var excerpt string
		if err := rows.Scan(&observationID, &excerpt); err != nil {
			return fmt.Errorf("scan erased observation citation: %w", err)
		}
		drop(observationID, excerpt)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate erased observation citations: %w", err)
	}
	return nil
}

// eraseDeletedRetainedObservationCitationsTx clears the excerpt and source URL
// of every retained citation whose message no longer exists, using the same
// live-coordinate rule as evidence erasure.
func (s *Store) eraseDeletedRetainedObservationCitationsTx(
	ctx context.Context, q ConversationPolicyTx, drop func(int64, string),
) error {
	rows, err := q.QueryContext(ctx,
		`SELECT id, retained_citations FROM person_observations WHERE retained_citations <> ''`)
	if err != nil {
		return fmt.Errorf("list retained observation citations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	type stored struct {
		id  int64
		raw string
	}
	var observations []stored
	for rows.Next() {
		var row stored
		if err := rows.Scan(&row.id, &row.raw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan retained observation citations: %w", err)
		}
		observations = append(observations, row)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close retained observation citations: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate retained observation citations: %w", err)
	}
	for _, observation := range observations {
		retained, err := decodeRetainedObservationCitations(observation.raw)
		if err != nil {
			return err
		}
		changed := false
		for i, item := range retained.Items {
			if item.Evidence.Excerpt == "" && item.Evidence.SourceURL == "" {
				continue
			}
			ref, err := peoplesweep.DecodePersonSweepEvidenceRef(item.Evidence.SourceRef)
			if err != nil {
				continue
			}
			live, err := s.liveCitedMessages(ctx, q, []int64{ref.MessageID})
			if err != nil {
				return err
			}
			cited := citedMessage{sourceID: ref.SourceID, sourceMessageID: ref.SourceMessageID}
			if slices.Contains(live[ref.MessageID], cited) {
				continue
			}
			drop(observation.id, item.Evidence.Excerpt)
			retained.Items[i].Evidence.Excerpt = ""
			retained.Items[i].Evidence.SourceURL = ""
			changed = true
		}
		if !changed {
			continue
		}
		encoded, err := json.Marshal(retained)
		if err != nil {
			return fmt.Errorf("encode erased observation citations: %w", err)
		}
		if _, err := q.ExecContext(ctx, s.dialect.Rebind(
			`UPDATE person_observations SET retained_citations = ? WHERE id = ?`),
			string(encoded), observation.id); err != nil {
			return fmt.Errorf("erase retained observation citations: %w", err)
		}
	}
	return nil
}

// dropObservationEventQuotesTx removes every quote found in an erased excerpt
// from an observation's reinforcement events, keeping the events and their
// other details.
func (s *Store) dropObservationEventQuotesTx(
	ctx context.Context, q ConversationPolicyTx, observationID int64, excerpts []string,
) error {
	rows, err := q.QueryContext(ctx, s.dialect.Rebind(`SELECT id, detail FROM person_observation_events
		WHERE observation_id = ? AND event = 'reinforced'`), observationID)
	if err != nil {
		return fmt.Errorf("list observation reinforcement events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	details := map[int64]string{}
	for rows.Next() {
		var id int64
		var raw string
		if err := rows.Scan(&id, &raw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan observation reinforcement event: %w", err)
		}
		details[id] = raw
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close observation reinforcement events: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate observation reinforcement events: %w", err)
	}
	for id, raw := range details {
		var detail struct {
			Quotes         []string `json:"quotes"`
			OwnerAssertion bool     `json:"owner_assertion,omitempty"`
		}
		if err := json.Unmarshal([]byte(raw), &detail); err != nil {
			return fmt.Errorf("decode observation reinforcement event: %w", err)
		}
		kept := slices.DeleteFunc(slices.Clone(detail.Quotes), func(quote string) bool {
			return slices.ContainsFunc(excerpts, func(excerpt string) bool { return strings.Contains(excerpt, quote) })
		})
		if len(kept) == len(detail.Quotes) {
			continue
		}
		detail.Quotes = kept
		encoded, err := json.Marshal(detail)
		if err != nil {
			return fmt.Errorf("encode observation reinforcement event: %w", err)
		}
		if _, err := q.ExecContext(ctx, s.dialect.Rebind(
			`UPDATE person_observation_events SET detail = ? WHERE id = ?`), string(encoded), id); err != nil {
			return fmt.Errorf("erase observation reinforcement quotes: %w", err)
		}
	}
	return nil
}
