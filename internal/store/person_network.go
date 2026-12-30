package store

import (
	"database/sql"

	"go.kenn.io/msgvault/internal/personnetwork"
)

// PersonNetwork binds the graph reader to this archive's SQL dialect and query log.
func (s *Store) PersonNetwork() *personnetwork.Reader {
	return personnetwork.New(s.db, s.bytewiseTextCollation(),
		s.dialect.BoolTrueExpr("employment.is_current"), personNetworkDateFromColumns, ErrPersonNotFound)
}

func personNetworkDateFromColumns(year, month, day sql.NullInt64) *string {
	date := ScanPartialDate(year, month, day)
	if date.IsZero() {
		return nil
	}
	value := date.String()
	return &value
}
