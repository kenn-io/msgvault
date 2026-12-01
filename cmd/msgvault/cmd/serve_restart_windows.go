//go:build windows

package cmd

import (
	"context"
	"os"

	"go.kenn.io/kit/daemon"
)

var reexecServe = func(ctx context.Context, executable string, args, env []string) error {
	return daemon.StartDetached(ctx, daemon.StartDetachedOptions{
		Executable: executable,
		Args:       args[1:],
		Env:        env,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
	})
}
