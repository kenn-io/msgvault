//go:build !cgo

package testutil

import (
	"testing"

	"go.kenn.io/msgvault/internal/store"
)

// ReuseSQLiteStores runs the tests of m. Builds without CGO have no SQLite.
func ReuseSQLiteStores(m *testing.M) int { return m.Run() }

func reusedSQLiteStore(*testing.T) *store.Store { return nil }
