//go:build cgo

package duckdbutil

import (
	"errors"

	"github.com/duckdb/duckdb-go/v2"

	// Exit with a message instead of crashing on CPUs DuckDB cannot run on.
	_ "go.kenn.io/msgvault/internal/cpucheck"
)

// Available reports whether this build includes the DuckDB driver.
const Available = true

// IsOutOfMemory reports a DuckDB memory or temporary-storage exhaustion error.
func IsOutOfMemory(err error) bool {
	resourceErr, ok := errors.AsType[*duckdb.Error](err)
	return ok && resourceErr.Type == duckdb.ErrorTypeOutOfMemory
}

// MapEntries returns the keys and values of a scanned MAP. ok is false for a
// value of another type.
func MapEntries(value any) (keys, values []any, ok bool) {
	entries, ok := value.(duckdb.OrderedMap)
	return entries.Keys(), entries.Values(), ok
}
