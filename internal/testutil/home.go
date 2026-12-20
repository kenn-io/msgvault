package testutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// RunWithTempHome runs a test package with an empty home on Unix and Windows.
// If provided, setup runs before the home changes so it can preserve toolchain
// paths and create fixtures outside the home but under the same cleanup root.
func RunWithTempHome(m *testing.M, setup func(root, home string) error) (code int) {
	root, err := os.MkdirTemp(os.Getenv("GOTMPDIR"), "msgvault-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create test root:", err)
		return 1
	}
	defer func() {
		// #nosec G703 -- Remove only the fresh directory MkdirTemp created
		// under Go's trusted test scratch directory (GOTMPDIR or the OS default).
		if err := os.RemoveAll(root); err != nil {
			fmt.Fprintln(os.Stderr, "remove test root:", err)
			// Windows keeps loaded DLLs, such as DuckDB's extension under
			// the home, locked until the process exits. Runner temp is ephemeral.
			if runtime.GOOS != "windows" {
				code = 1
			}
		}
	}()

	home := filepath.Join(root, "home")
	// #nosec G703 -- "home" is a fixed child of the fresh MkdirTemp directory.
	err = os.Mkdir(home, 0700)
	if err == nil && setup != nil {
		err = setup(root, home)
	}
	if err == nil {
		// Re-executed helpers may call os.Exit. Nest their scratch space
		// here so the parent removes their homes and executables too.
		err = errors.Join(os.Setenv("HOME", home), os.Setenv("USERPROFILE", home), os.Setenv("GOTMPDIR", root))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "set up test home:", err)
		return 1
	}
	return m.Run()
}
