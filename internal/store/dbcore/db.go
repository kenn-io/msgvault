package dbcore

import "time"

type Dialect interface {
	Rebind(query string) string
	Now() string
	SelectForUpdate() string
	TimestampParam(t time.Time) any
	// InsertOrIgnore rewrites a complete "INSERT OR IGNORE INTO" statement.
	InsertOrIgnore(query string) string
}

// BoundTx carries the dialect of an existing transaction into shared statements.
type BoundTx struct {
	Tx
	Dialect

	Postgres bool
}
