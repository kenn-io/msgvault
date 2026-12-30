package clitest

import (
	"os"
	"testing"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/testutil"
)

// Run gives command tests a temporary archive and avoids syncing fixture databases to disk.
func Run(m *testing.M) int {
	sqliteutil.SkipDiskSyncForTests()
	return testutil.RunWithTempHome(m, func(_, home string) error { return os.Setenv("MSGVAULT_HOME", home) })
}
