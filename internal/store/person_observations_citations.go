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
	seen := map[int64]bool{}
	for _, item := range retained.Items {
		seen[item.Citation.EvidenceID] = true
	}
	for _, c := range citations {
		if seen[c.EvidenceID] {
			continue
		}
		evidence, err := s.loadPersonFactEvidenceByIDTx(ctx, tx, row.PersonID, c.EvidenceID)
		if err != nil {
			return err
		}
		supported, err := s.latestEvidenceSupportedTx(ctx, tx, []int64{c.EvidenceID})
		if err != nil {
			return err
		}
		retained.Items = append(retained.Items, retainedObservationCitation{c, evidence.Input, supported[c.EvidenceID]})
		seen[c.EvidenceID] = true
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
	seen := map[int64]bool{}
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
		seen[c.EvidenceID] = true
	}
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT retained_citations FROM person_observations WHERE id=?`, row.ID).Scan(&raw); err != nil {
		return nil, err
	}
	retained, err := decodeRetainedObservationCitations(raw)
	if err != nil {
		return nil, err
	}
	for _, item := range retained.Items {
		c := item.Citation
		if seen[c.EvidenceID] || !item.Supported || c.Exclusion != "" {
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
	if !supported || c.Exclusion != "" {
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

// Summaries include retained evidence without opening message bodies in list
// queries. Mention dates remain historical; supported counts respect liveness.
func (s *Store) observationSummaryCitations(ctx context.Context, q contextRowsQuerier, id int64) ([]personobs.Citation, map[int64]bool, error) {
	citations, err := s.observationCitations(ctx, q, id)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, 0, len(citations))
	seen := map[int64]bool{}
	for _, c := range citations {
		ids = append(ids, c.EvidenceID)
		seen[c.EvidenceID] = true
	}
	supported, err := s.latestEvidenceSupportedTx(ctx, q, ids)
	if err != nil {
		return nil, nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT retained_citations FROM person_observations WHERE id=?`, id)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var raw string
	for rows.Next() {
		if err := rows.Scan(&raw); err != nil {
			return nil, nil, err
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, nil, err
	}
	retained, err := decodeRetainedObservationCitations(raw)
	if err != nil {
		return nil, nil, err
	}
	for _, item := range retained.Items {
		c := item.Citation
		if seen[c.EvidenceID] {
			continue
		}
		seen[c.EvidenceID] = true
		exclusion, found, err := s.observationMessageExclusion(ctx, q, c.Leaf.MessageID)
		if err != nil {
			return nil, nil, err
		}
		supported[c.EvidenceID] = item.Supported && found && exclusion == "" && c.Exclusion == ""
		citations = append(citations, c)
	}
	return citations, supported, nil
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
