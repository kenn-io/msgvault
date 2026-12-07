package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personobs"
)

// A subset exports owner profile state, not the machine fact ledger. Selected
// quotes use the same observation-local payload as merge recovery.
func copySubsetOwnerObservations(ctx context.Context, tx *sql.Tx) error {
	exists, err := sourceTableExists(ctx, tx, personObservationsTableName)
	if err != nil || !exists {
		return err
	}
	for _, spec := range []struct{ table, where string }{
		{personObservationsTableName, `origin='owner' AND person_id IN (SELECT id FROM persons)`},
		{"person_observation_events", `observation_id IN (SELECT id FROM person_observations)`},
		{"person_observation_categories", `observation_id IN (SELECT id FROM person_observations)`},
		{"person_observation_suppressions", `person_id IN (SELECT id FROM persons)`},
		{"person_observation_clocks", `person_id IN (SELECT id FROM persons)`},
	} {
		cols, err := commonColumns(ctx, tx, spec.table)
		if err != nil {
			return err
		}
		expressions := append([]string(nil), cols...)
		for i, col := range cols {
			switch col {
			case quoteIdentifier("generation_id"), quoteIdentifier("evidence_id"):
				expressions[i] = "NULL"
			case quoteIdentifier("retained_citations"):
				expressions[i] = "''"
			case quoteIdentifier("subject_person_id"):
				expressions[i] = `CASE WHEN subject_person_id IN (SELECT id FROM persons) THEN subject_person_id ELSE NULL END`
			case quoteIdentifier("superseded_by_id"):
				expressions[i] = `CASE WHEN superseded_by_id IN (SELECT id FROM src.person_observations WHERE origin='owner' AND person_id IN (SELECT id FROM persons)) THEN superseded_by_id ELSE NULL END`
			case quoteIdentifier("related_observation_id"):
				expressions[i] = `CASE WHEN related_observation_id IN (SELECT id FROM person_observations) THEN related_observation_id ELSE NULL END`
			}
		}
		// #nosec G701 -- table, predicate, and expressions are internal templates; commonColumns quotes schema columns.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`INSERT INTO %s (%s) SELECT %s FROM src.%s WHERE %s`,
			spec.table, strings.Join(cols, ","), strings.Join(expressions, ","), spec.table, spec.where)); err != nil {
			return fmt.Errorf("copy subset %s: %w", spec.table, err)
		}
	}
	// Suppressions and decision history name observations by ID, so the
	// subset never reissues an ID the source used, even when no observation
	// survives the export.
	var ceiling int64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(
		COALESCE((SELECT seq FROM src.sqlite_sequence WHERE name = ?), 0),
		COALESCE((SELECT MAX(id) FROM src.person_observations), 0))`, personObservationsTableName).Scan(&ceiling); err != nil {
		return fmt.Errorf("read source observation ID ceiling: %w", err)
	}
	if ceiling > 0 {
		if err := advanceSubsetSQLiteSequence(ctx, tx, personObservationsTableName, ceiling); err != nil {
			return err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,retained_citations FROM src.person_observations WHERE id IN (SELECT id FROM person_observations)`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type sourceRow struct {
		id  int64
		raw string
	}
	var owners []sourceRow
	for rows.Next() {
		var row sourceRow
		if err := rows.Scan(&row.id, &row.raw); err != nil {
			_ = rows.Close()
			return err
		}
		owners = append(owners, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, owner := range owners {
		retained, err := decodeRetainedObservationCitations(owner.raw)
		if err != nil {
			return err
		}
		linked, err := subsetLinkedObservationCitations(ctx, tx, owner.id)
		if err != nil {
			return err
		}
		retained.Items = append(retained.Items, linked...)
		kept := retained.Items[:0]
		seen := map[observationCitationKey]bool{}
		quotes := map[string]bool{}
		var cited []personobs.Citation
		for _, item := range retained.Items {
			// A hard delete erased this quote; the statement stays without it.
			if item.Evidence.Excerpt == "" {
				continue
			}
			selected, err := subsetCitedMessageSelected(ctx, tx, item)
			if err != nil {
				return err
			}
			if !selected || seen[observationCitationID(item.Citation)] {
				continue
			}
			quote, err := observationCitationQuote(item.Citation, item.Evidence)
			if err != nil {
				return err
			}
			seen[observationCitationID(item.Citation)] = true
			quotes[quote] = true
			kept = append(kept, item)
			cited = append(cited, item.Citation)
		}
		mentions, firstSeen, lastSeen := observationCitationTimes(cited)
		retained.Items = kept
		encoded := ""
		if len(kept) > 0 {
			data, err := json.Marshal(retained)
			if err != nil {
				return err
			}
			encoded = string(data)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_observations SET retained_citations=?,mention_count=?,first_seen_at=?,last_seen_at=? WHERE id=?`, encoded, mentions, firstSeen, lastSeen, owner.id); err != nil {
			return err
		}
		if err := filterSubsetObservationEventQuotes(ctx, tx, owner.id, quotes); err != nil {
			return err
		}
	}
	return nil
}

// subsetCitedMessageSelected reports whether the cited message is selected
// and is still the message the evidence quoted. SQLite can give a purged
// message's ID to a later import, so the source coordinates must match too.
func subsetCitedMessageSelected(ctx context.Context, tx *sql.Tx, item retainedObservationCitation) (bool, error) {
	ref, err := peoplesweep.DecodePersonSweepEvidenceRef(item.Evidence.SourceRef)
	if err != nil {
		return false, nil //nolint:nilerr // A ref that does not decode cites no message to export.
	}
	var selected bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM selected_messages s
		JOIN src.messages m ON m.id=s.id
		WHERE s.id=? AND ((m.source_id=? AND COALESCE(m.source_message_id,'')=?)
			OR EXISTS(SELECT 1 FROM src.source_merge_messages sm
				WHERE sm.message_id=m.id AND sm.original_source_id=? AND sm.original_message_id=?)))`,
		item.Citation.Leaf.MessageID, ref.SourceID, ref.SourceMessageID, ref.SourceID, ref.SourceMessageID,
	).Scan(&selected)
	if err != nil {
		return false, fmt.Errorf("match subset cited message: %w", err)
	}
	return selected, nil
}

func subsetLinkedObservationCitations(ctx context.Context, tx *sql.Tx, id int64) ([]retainedObservationCitation, error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.evidence_id,c.quote_start,c.quote_end,c.quote_sha256,c.exclusion_reason,c.message_id,c.conversation_id,c.conversation_kind,c.authored_by_person,c.author_is_owner,c.event_time,
 COALESCE((SELECT latest.supported FROM src.person_fact_evidence_status_events latest
 JOIN src.person_fact_generations generation ON generation.id=latest.generation_id
 WHERE latest.person_id=e.person_id AND latest.evidence_key=e.evidence_key AND latest.source_version=e.source_version
 ORDER BY generation.resolved_at DESC,latest.id DESC LIMIT 1),TRUE),`+personFactEvidenceColumns+`
 FROM src.person_observation_evidence c JOIN src.person_fact_evidence e ON e.id=c.evidence_id
 WHERE c.observation_id=? AND c.message_id IN (SELECT id FROM selected_messages)`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var items []retainedObservationCitation
	for rows.Next() {
		var c personobs.Citation
		var event requiredTimestamp
		var supported bool
		evidence, err := scanPersonFactEvidenceWithPrefix(rows, &c.EvidenceID, &c.QuoteStart, &c.QuoteEnd, &c.QuoteSHA256, &c.Exclusion, &c.Leaf.MessageID, &c.Leaf.ConversationID, &c.Leaf.ConversationKind, &c.Leaf.AuthoredByPerson, &c.Leaf.AuthorIsOwner, &event, &supported)
		if err != nil {
			return nil, err
		}
		c.Leaf.EventTime = event.Time
		items = append(items, retainedObservationCitation{Citation: c, Evidence: evidence.Input, Supported: supported})
	}
	return items, rows.Err()
}

func filterSubsetObservationEventQuotes(ctx context.Context, tx *sql.Tx, id int64, quotes map[string]bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT id,detail FROM person_observation_events WHERE observation_id=? AND event='reinforced'`, id)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	details := map[int64]string{}
	for rows.Next() {
		var eventID int64
		var raw string
		if err := rows.Scan(&eventID, &raw); err != nil {
			_ = rows.Close()
			return err
		}
		details[eventID] = raw
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for eventID, raw := range details {
		encoded, err := filterObservationEventQuotes(raw, quotes)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_observation_events SET detail=? WHERE id=?`, encoded, eventID); err != nil {
			return err
		}
	}
	return nil
}

// Fact generations are not exported by subsets, so packets requiring their history are incomplete.
func subsetObservationSnapshotNeedsLedger(row personMergeSnapshotRow) bool {
	switch row.TableName {
	case "person_observation_evidence", "person_observation_premises":
		return true
	case personObservationsTableName:
		return personSplitSnapshotRowText(row, "origin") != "owner" || personSplitSnapshotRowText(row, "retained_citations") != ""
	case "person_observation_events":
		if personSplitSnapshotRowInteger(row, "generation_id") != 0 || personSplitSnapshotRowInteger(row, "evidence_id") != 0 {
			return true
		}
		if personSplitSnapshotRowText(row, "event") == "reinforced" {
			var detail struct {
				Quotes []string `json:"quotes"`
			}
			return json.Unmarshal([]byte(personSplitSnapshotRowText(row, "detail")), &detail) != nil || len(detail.Quotes) > 0
		}
	}
	return false
}
