//go:build cgo

package sqliteplanner

import (
	"context"
	"errors"

	"github.com/mattn/go-sqlite3"
)

// IsContention reports errors that mean the database was busy rather
// than broken: expected on a loaded archive and retried later.
func IsContention(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if sqliteErr, ok := errors.AsType[sqlite3.Error](err); ok {
		switch sqliteErr.Code {
		case sqlite3.ErrBusy, sqlite3.ErrLocked, sqlite3.ErrInterrupt:
			return true
		}
	}
	return false
}
