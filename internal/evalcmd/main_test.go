//go:build sqlite_vec

package evalcmd

import (
	"os"
	"testing"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMain(m *testing.M) {
	sqliteutil.SkipDiskSyncForTests()
	os.Exit(testutil.RunWithTempHome(m, nil))
}
