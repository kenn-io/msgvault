//go:build !windows

package cmd

import (
	"context"
	"syscall"
)

var reexecServe = func(_ context.Context, executable string, args, env []string) error {
	return syscall.Exec(executable, args, env) //nolint:gosec // Re-execute the current binary with its original arguments.
}
