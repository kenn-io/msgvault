package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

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
	rows, err := tx.QueryContext(ctx, `SELECT id,retained_citations FROM src.person_observations WHERE id IN (SELECT id FROM person_observations)`)
	if err != nil {
		return err
	}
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
		seen := map[int64]bool{}
		quotes := map[string]bool{}
		mentions := map[int64]bool{}
		var firstSeen, lastSeen *time.Time
		for _, item := range retained.Items {
			var selected bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM selected_messages WHERE id=?)`, item.Citation.Leaf.MessageID).Scan(&selected); err != nil {
				return err
			}
			if !selected || seen[item.Citation.EvidenceID] {
				continue
			}
			quote, err := observationCitationQuote(item.Citation, item.Evidence)
			if err != nil {
				return err
			}
			seen[item.Citation.EvidenceID] = true
			quotes[quote] = true
			if item.Citation.Exclusion == "" {
				mentions[item.Citation.Leaf.MessageID] = true
				at := item.Citation.Leaf.EventTime
				if firstSeen == nil || at.Before(*firstSeen) {
					firstSeen = &at
				}
				if lastSeen == nil || at.After(*lastSeen) {
					lastSeen = &at
				}
			}
			kept = append(kept, item)
		}
		retained.Items = kept
		encoded := ""
		if len(kept) > 0 {
			data, err := json.Marshal(retained)
			if err != nil {
				return err
			}
			encoded = string(data)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_observations SET retained_citations=?,mention_count=?,first_seen_at=?,last_seen_at=? WHERE id=?`, encoded, len(mentions), firstSeen, lastSeen, owner.id); err != nil {
			return err
		}
		if err := filterSubsetObservationEventQuotes(ctx, tx, owner.id, quotes); err != nil {
			return err
		}
	}
	return nil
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
		var detail struct {
			Quotes         []string `json:"quotes"`
			OwnerAssertion bool     `json:"owner_assertion,omitempty"`
		}
		if err := json.Unmarshal([]byte(raw), &detail); err != nil {
			return fmt.Errorf("decode subset observation event: %w", err)
		}
		kept := detail.Quotes[:0]
		for _, quote := range detail.Quotes {
			if quotes[quote] {
				kept = append(kept, quote)
			}
		}
		detail.Quotes = kept
		encoded, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE person_observation_events SET detail=? WHERE id=?`, string(encoded), eventID); err != nil {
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
