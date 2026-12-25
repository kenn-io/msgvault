package subsetcopy_test

import (
	"os"
	"testing"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMain(m *testing.M) {
	// Subset copies open throwaway databases with production durability.
	sqliteutil.SkipDiskSyncForTests()
	os.Exit(testutil.RunWithTempHome(m, nil))
}
