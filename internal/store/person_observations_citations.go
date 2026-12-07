package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/personobs"
)

// The absorbed fact ledger is intentionally discarded by a merge. These
// observation-local citations retain provenance, never a substitute fact ledger.
// Readers validate the original source before exposing a retained quote.
type retainedObservationCitations struct {
	Version int                           `json:"version"`
	Items   []retainedObservationCitation `json:"items"`
}
type retainedObservationCitation struct {
	Citation  personobs.Citation        `json:"citation"`
	Evidence  personfacts.EvidenceInput `json:"evidence"`
	Supported bool                      `json:"supported"`
}

// SQLite may reuse ledger IDs after merge; the source and quote must also match.
type observationCitationKey struct {
	EvidenceID, MessageID int64
	QuoteStart, QuoteEnd  int
	QuoteSHA256           string
}

func observationCitationID(c personobs.Citation) observationCitationKey {
	return observationCitationKey{c.EvidenceID, c.Leaf.MessageID, c.QuoteStart, c.QuoteEnd, c.QuoteSHA256}
}

func decodeRetainedObservationCitations(raw string) (retainedObservationCitations, error) {
	result := retainedObservationCitations{Version: 1}
	if raw == "" {
		return result, nil
	}
	result.Version = 0
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return result, fmt.Errorf("%w: observation citations: %w", ErrPersonMergeSnapshotCorrupt, err)
	}
	if result.Version != 1 {
		return result, fmt.Errorf("%w: observation citation version %d", ErrPersonMergeSnapshotCorrupt, result.Version)
	}
	for _, item := range result.Items {
		if utf8.RuneCountInString(item.Evidence.Excerpt) > personfacts.MaxEvidenceExcerptRunes {
			return result, fmt.Errorf("%w: observation excerpt exceeds limit", ErrPersonMergeSnapshotCorrupt)
		}
		// A hard delete of the cited message erased this copy's text.
		if item.Evidence.Excerpt == "" {
			continue
		}
		if _, err := observationCitationQuote(item.Citation, item.Evidence); err != nil {
			return result, err
		}
	}
	return result, nil
}
func observationCitationQuote(c personobs.Citation, e personfacts.EvidenceInput) (string, error) {
	runes := []rune(e.Excerpt)
	if c.QuoteStart < 0 || c.QuoteEnd <= c.QuoteStart || c.QuoteEnd > len(runes) {
		return "", fmt.Errorf("%w: observation quote span", ErrPersonMergeSnapshotCorrupt)
	}
	quote := string(runes[c.QuoteStart:c.QuoteEnd])
	hash := sha256.Sum256([]byte(quote))
	if hex.EncodeToString(hash[:]) != c.QuoteSHA256 {
		return "", fmt.Errorf("%w: observation quote digest", ErrPersonMergeSnapshotCorrupt)
	}
	return quote, nil
}
func (s *Store) retainObservationCitationsTx(ctx context.Context, tx *loggedTx, id int64) error {
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT retained_citations FROM person_observations WHERE id=?`, id).Scan(&raw); err != nil {
		return err
	}
	retained, err := decodeRetainedObservationCitations(raw)
	if err != nil {
		return err
	}
	row, err := s.loadObservationTx(ctx, tx, id)
	if err != nil {
		return err
	}
	_, ancestors, err := s.observationPremiseAncestorsTx(ctx, tx, row.PersonID, []int64{id})
	if err != nil {
		return err
	}
	var citations []personobs.Citation
	for _, ancestorID := range ancestors {
		items, err := s.observationCitations(ctx, tx, ancestorID)
		if err != nil {
			return err
		}
		citations = append(citations, items...)
	}
	seen := map[observationCitationKey]bool{}
	for _, item := range retained.Items {
		seen[observationCitationID(item.Citation)] = true
	}
	for _, c := range citations {
		if seen[observationCitationID(c)] {
			continue
		}
		evidence, err := s.loadPersonFactEvidenceByIDTx(ctx, tx, row.PersonID, c.EvidenceID)
		if err != nil {
			return err
		}
		// A hard delete of the cited message erases the evidence excerpt, so
		// there is no quote left to keep.
		if evidence.Input.Excerpt == "" {
			continue
		}
		supported, err := s.latestEvidenceSupportedTx(ctx, tx, []int64{c.EvidenceID})
		if err != nil {
			return err
		}
		retained.Items = append(retained.Items, retainedObservationCitation{c, evidence.Input, supported[c.EvidenceID]})
		seen[observationCitationID(c)] = true
	}
	if len(retained.Items) == 0 {
		return nil
	}
	encoded, err := json.Marshal(retained)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE person_observations SET retained_citations=? WHERE id=?`, string(encoded), id)
	return err
}
func (s *Store) observationDetailCitationsTx(ctx context.Context, tx *loggedTx, row personobs.Observation) ([]personobs.Citation, error) {
	citations, err := s.observationCitations(ctx, tx, row.ID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, 0, len(citations))
	for _, c := range citations {
		ids = append(ids, c.EvidenceID)
	}
	supported, err := s.latestEvidenceSupportedTx(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	for i, c := range citations {
		evidence, err := s.loadPersonFactEvidenceByIDTx(ctx, tx, row.PersonID, c.EvidenceID)
		if err != nil {
			return nil, err
		}
		citations[i].Quote, err = s.currentObservationCitationQuoteTx(ctx, tx, row.PersonID, c, evidence.Input, supported[c.EvidenceID])
		if err != nil {
			return nil, err
		}
	}
	retained, err := s.distinctRetainedObservationCitations(ctx, tx, row.ID, citations)
	if err != nil {
		return nil, err
	}
	for _, item := range retained {
		c := item.Citation
		if !item.Supported || c.Exclusion != "" {
			continue
		}
		c.Quote, err = s.currentObservationCitationQuoteTx(ctx, tx, row.PersonID, c, item.Evidence, item.Supported)
		if err != nil {
			return nil, err
		}
		if c.Quote == "" {
			continue
		}
		citations = append(citations, c)
	}
	return citations, nil
}

// Linked citations keep their historical IDs and exclusions for healing, but
// quoted text on both linked and retained reads requires a current source.
func (s *Store) currentObservationCitationQuoteTx(ctx context.Context, tx *loggedTx, personID int64, c personobs.Citation, input personfacts.EvidenceInput, supported bool) (string, error) {
	if !supported || c.Exclusion != "" || input.Excerpt == "" {
		return "", nil
	}
	// Alignment reads the message through the person's linked identities. A
	// person who has lost every linked address or handle can no longer show
	// that the message is theirs, so the quote is withheld rather than failing
	// the read.
	person, err := s.getPersonTx(ctx, tx, personID)
	if err != nil {
		return "", err
	}
	if len(person.ParticipantIDs) == 0 {
		return "", nil
	}
	input.PersonID = personID
	input.SubjectPersonID = &personID
	alignment, err := (PersonSweepEvidenceAligner{Store: s}).alignTx(ctx, tx, input)
	if errors.Is(err, peoplesweep.ErrSourceTextUnavailable) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !alignment.Accepted {
		return "", nil
	}
	exclusion, found, err := s.observationMessageExclusion(ctx, tx, c.Leaf.MessageID)
	if err != nil {
		return "", err
	}
	if !found || exclusion != "" {
		return "", nil
	}
	return observationCitationQuote(c, input)
}

// distinctRetainedObservationCitations returns retained items not already
// linked. SQLite may reuse ledger IDs, so identity includes source and quote.
func (s *Store) distinctRetainedObservationCitations(ctx context.Context, q contextRowsQuerier, id int64, linked []personobs.Citation) ([]retainedObservationCitation, error) {
	rows, err := q.QueryContext(ctx, `SELECT retained_citations FROM person_observations WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	var raw string
	for rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return nil, err
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	retained, err := decodeRetainedObservationCitations(raw)
	if err != nil {
		return nil, err
	}
	seen := make(map[observationCitationKey]bool, len(linked)+len(retained.Items))
	for _, c := range linked {
		seen[observationCitationID(c)] = true
	}
	distinct := retained.Items[:0]
	for _, item := range retained.Items {
		if key := observationCitationID(item.Citation); !seen[key] {
			seen[key] = true
			distinct = append(distinct, item)
		}
	}
	return distinct, nil
}

// Summaries include retained evidence without opening message bodies. Mention
// dates remain historical; retained support requires a live included source.
// row.SupportedCount already holds the authoritative linked-ledger count.
func (s *Store) addRetainedObservationSummary(ctx context.Context, q contextRowsQuerier, row *personobs.Observation, citations []personobs.Citation) error {
	retained, err := s.distinctRetainedObservationCitations(ctx, q, row.ID, citations)
	if err != nil {
		return err
	}
	for _, item := range retained {
		c := item.Citation
		citations = append(citations, c)
		if !item.Supported || c.Exclusion != personobs.ExclusionReasonNone || item.Evidence.Excerpt == "" {
			continue
		}
		current, err := retainedCitationMessageCurrent(ctx, q, item)
		if err != nil {
			return err
		}
		if !current {
			continue
		}
		exclusion, found, err := s.observationMessageExclusion(ctx, q, c.Leaf.MessageID)
		if err != nil {
			return err
		}
		if found && exclusion == personobs.ExclusionReasonNone {
			row.SupportedCount++
		}
	}
	row.MentionCount, row.FirstSeenAt, row.LastSeenAt = observationCitationTimes(citations)
	return nil
}

// retainedCitationMessageCurrent reports whether the retained citation's
// message is still the one its evidence quoted. SQLite can give a purged
// message's ID to a later import, so the source coordinates must match too.
func retainedCitationMessageCurrent(ctx context.Context, q contextRowsQuerier, item retainedObservationCitation) (bool, error) {
	ref, err := peoplesweep.DecodePersonSweepEvidenceRef(item.Evidence.SourceRef)
	if err != nil {
		return false, nil // A ref that does not decode cites no current message.
	}
	rows, err := q.QueryContext(ctx, `SELECT 1 FROM messages m
		WHERE m.id = ? AND ((m.source_id = ? AND COALESCE(m.source_message_id, '') = ?)
			OR EXISTS (SELECT 1 FROM source_merge_messages sm
				WHERE sm.message_id = m.id AND sm.original_source_id = ? AND sm.original_message_id = ?))`,
		item.Citation.Leaf.MessageID, ref.SourceID, ref.SourceMessageID, ref.SourceID, ref.SourceMessageID)
	if err != nil {
		return false, fmt.Errorf("match retained citation message: %w", err)
	}
	defer func() { _ = rows.Close() }()
	current := rows.Next()
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("match retained citation message: %w", err)
	}
	return current, nil
}

func observationCitationTimes(citations []personobs.Citation) (int, *time.Time, *time.Time) {
	mentions := map[int64]bool{}
	var first, last *time.Time
	for _, c := range citations {
		if c.Exclusion != "" {
			continue
		}
		mentions[c.Leaf.MessageID] = true
		at := c.Leaf.EventTime
		if first == nil || at.Before(*first) {
			first = &at
		}
		if last == nil || at.After(*last) {
			last = &at
		}
	}
	return len(mentions), first, last
}

func (s *Store) copyRetainedObservationCitationsTx(ctx context.Context, tx *loggedTx, fromID, toID int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE person_observations SET retained_citations=(SELECT retained_citations FROM person_observations WHERE id=?) WHERE id=?`, fromID, toID); err != nil {
		return err
	}
	return s.recomputeObservationCitationSummaryTx(ctx, tx, toID)
}
