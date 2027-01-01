package dbcore

import (
	"go.kenn.io/msgvault/internal/sqliteutil"
)

// TimeKey orders instants chronologically on SQLite, whose timestamp
// columns may contain strings with different UTC offsets. PostgreSQL stores
// these values as timestamptz and already compares them by instant.
func TimeKey(postgres bool, expression string) string {
	if postgres {
		return expression
	}
	return sqliteutil.TimestampKeyFunction + "(" + expression + ")"
}
