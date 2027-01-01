package enrichment

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

func (s *Store) ListPersonEnrichmentAttemptCitationsContext(
	ctx context.Context, attemptID int64,
) ([]ledger.Citation, error) {
	if attemptID <= 0 {
		return nil, errors.New("person enrichment attempt ID must be positive")
	}
	rows, err := s.db.QueryContext(ctx, `SELECT c.id, c.person_id, c.citation_key,
		c.canonical_url, c.title, c.publisher, c.excerpt, c.published_at,
		c.retrieved_at, c.created_at
		FROM person_enrichment_attempt_citations ac
		JOIN person_enrichment_citations c ON c.id = ac.citation_id
		WHERE ac.attempt_id = ? ORDER BY c.citation_key, c.id`, attemptID)
	if err != nil {
		return nil, fmt.Errorf("list person enrichment attempt citations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make([]ledger.Citation, 0)
	for rows.Next() {
		citation, scanErr := ledger.ScanCitation(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan person enrichment attempt citation: %w", scanErr)
		}
		result = append(result, citation)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate person enrichment attempt citations: %w", err)
	}
	return result, nil
}

// LoadProviderProfile returns the exact immutable policy bound to one durable
// work item. Runtime-only timeouts and credentials are deliberately absent.
func (s *Store) LoadProviderProfile(
	ctx context.Context, fingerprint string,
) (personenrichment.ProviderProfile, error) {
	profile, err := ledger.LoadProfile(ctx, s.db, fingerprint, "")
	if err != nil {
		return personenrichment.ProviderProfile{}, err
	}
	if err := profile.Validate(); err != nil {
		return personenrichment.ProviderProfile{}, fmt.Errorf("validate loaded person enrichment profile: %w", err)
	}
	return profile, nil
}
