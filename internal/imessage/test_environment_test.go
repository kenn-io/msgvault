package imessage

import (
	"fmt"
	"os"
	"testing"
)

var testHome string

func TestMain(m *testing.M) {
	// Attachment filenames from chat.db can expand ~ even with a fixture database.
	home, err := os.MkdirTemp("", "msgvault-imessage-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create iMessage test home:", err)
		os.Exit(1)
	}
	for _, name := range []string{"HOME", "USERPROFILE", "MSGVAULT_HOME"} {
		if err := os.Setenv(name, home); err != nil {
			_ = os.RemoveAll(home)
			fmt.Fprintln(os.Stderr, "set iMessage test home:", err)
			os.Exit(1)
		}
	}
	testHome = home
	code := m.Run()
	if err := os.RemoveAll(home); err != nil {
		fmt.Fprintln(os.Stderr, "remove iMessage test home:", err)
		code = 1
	}
	os.Exit(code)
}
