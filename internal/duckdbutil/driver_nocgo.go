//go:build !cgo

package duckdbutil

// Available reports whether this build includes the DuckDB driver.
const Available = false

// IsOutOfMemory is false because this build cannot produce DuckDB errors.
func IsOutOfMemory(error) bool { return false }

// MapEntries always returns false without the DuckDB driver.
func MapEntries(any) (keys, values []any, ok bool) { return nil, nil, false }
