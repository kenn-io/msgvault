package imessage

import (
	"os"
	"testing"

	"go.kenn.io/msgvault/internal/testutil"
)

func TestMain(m *testing.M) {
	// Attachment filenames from chat.db can expand ~ even with a fixture database.
	os.Exit(testutil.RunWithTempHome(m, nil))
}
