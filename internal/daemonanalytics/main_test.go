package daemonanalytics

import (
	"os"
	"testing"

	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMain(m *testing.M) {
	sqliteutil.SkipDiskSyncForTests()
	duckdbutil.SkipExtensionSignaturesForTest()
	os.Exit(testutil.RunWithTempHome(m, func(root, _ string) error {
		publishedArchive.root = root
		return nil
	}))
}
