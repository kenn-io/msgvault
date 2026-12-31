package dbcore

import "time"

type Dialect interface {
	InsertOrIgnore(query string) string
	Rebind(query string) string
	Now() string
	SelectForUpdate() string
	TimestampParam(t time.Time) any
}

// BoundTx carries the dialect of an existing transaction into shared statements.
type BoundTx struct {
	Tx
	Dialect

	Postgres bool
}
