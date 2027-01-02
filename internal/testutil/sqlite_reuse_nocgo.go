//go:build !cgo

package testutil

import (
	"testing"

	"go.kenn.io/msgvault/internal/store"
)

// ReuseSQLiteStores runs the tests of m. Builds without CGO have no SQLite.
func ReuseSQLiteStores(m *testing.M) int { return m.Run() }

// AllowSQLiteStoreReuse does nothing without SQLite.
func AllowSQLiteStoreReuse(string) {}

// NewReusedSQLiteTestStore is NewSQLiteTestStore in builds without CGO.
func NewReusedSQLiteTestStore(t *testing.T) *store.Store {
	t.Helper()
	return NewSQLiteTestStore(t)
}

func reusedByDefault(*testing.T) *store.Store { return nil }
