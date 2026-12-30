//go:build !cgo

package duckdbutil

import (
	"context"
	"database/sql"
	"errors"
)

// Available reports whether this build includes the DuckDB driver.
const Available = false

// IsOutOfMemory is false because this build cannot produce DuckDB errors.
func IsOutOfMemory(error) bool { return false }

// MapEntries always returns false without the DuckDB driver.
func MapEntries(any) (keys, values []any, ok bool) { return nil, nil, false }

// ClassifyStatement fails because this build has no DuckDB driver.
func ClassifyStatement(*sql.Conn, string) (StatementKind, error) {
	return StatementOther, errors.New("this build does not include DuckDB")
}

// RegisterFold fails because this build has no DuckDB driver.
func RegisterFold(context.Context, *sql.DB) error {
	return errors.New("this build does not include DuckDB")
}

// DecimalText is false because this build cannot produce DuckDB values.
func DecimalText(any) (string, bool) { return "", false }

func execOnce(context.Context, *sql.Conn, string, func() bool) (sql.Result, error) {
	return nil, errors.New("this build does not include DuckDB")
}
