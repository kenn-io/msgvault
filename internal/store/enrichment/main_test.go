package enrichment_test

import (
	"os"
	"testing"

	"go.kenn.io/msgvault/internal/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.ReuseSQLiteStores(m)) }
