//go:build !windows

package cmd

import (
	"context"
	"os"
	"syscall"
)

var reexecServe = func(_ context.Context, args, env []string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	return syscall.Exec(executable, args, env) //nolint:gosec // Re-execute the current binary with its original arguments.
}
