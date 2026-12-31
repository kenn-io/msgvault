package ledger

import (
	"errors"
	"time"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

// Citation is the bounded public citation metadata linked to
// provider attempts. It contains no credential or private identifier.
type Citation struct {
	ID           int64      `json:"id"`
	PersonID     int64      `json:"person_id"`
	CitationKey  string     `json:"citation_key"`
	CanonicalURL string     `json:"canonical_url"`
	Title        string     `json:"title"`
	Publisher    string     `json:"publisher"`
	Excerpt      string     `json:"excerpt"`
	PublishedAt  *time.Time `json:"published_at,omitempty"`
	RetrievedAt  time.Time  `json:"retrieved_at"`
	CreatedAt    time.Time  `json:"created_at"`
}

func ScanCitation(row dbcore.Scanner) (Citation, error) {
	var citation Citation
	var published, retrieved, created sqliteutil.NullableTimestamp
	if err := row.Scan(&citation.ID, &citation.PersonID, &citation.CitationKey,
		&citation.CanonicalURL, &citation.Title, &citation.Publisher, &citation.Excerpt,
		&published, &retrieved, &created); err != nil {
		return citation, err
	}
	if !retrieved.Valid || !created.Valid {
		return citation, errors.New("person enrichment citation has invalid timestamps")
	}
	citation.PublishedAt = published.Ptr()
	citation.RetrievedAt = retrieved.Time
	citation.CreatedAt = created.Time
	return citation, nil
}
