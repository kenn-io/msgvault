package store

import "context"

// IntegrityErrors returns the problems found by SQLite's integrity check.
// PostgreSQL integrity checks require external administration tools.
func (s *Store) IntegrityErrors(ctx context.Context) ([]string, error) {
	if s.IsPostgreSQL() {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, "PRAGMA integrity_check(100)")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var integErrs []string
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return nil, err
		}
		if result != "ok" {
			integErrs = append(integErrs, result)
		}
	}
	return integErrs, rows.Err()
}
