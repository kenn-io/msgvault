package pushsync

import (
	"os"
	"testing"

	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func TestMain(m *testing.M) {
	os.Exit(clitest.Run(m))
}
