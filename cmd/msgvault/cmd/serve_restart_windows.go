//go:build windows

package cmd

import (
	"context"
	"fmt"
	"os"
	"syscall"

	"go.kenn.io/kit/daemon"
	"golang.org/x/sys/windows"
)

var reexecServe = func(ctx context.Context, args, env []string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if os.Getenv(serveBackgroundChildEnv) == "1" {
		child := newServeBackgroundCommandForRun(executable, args[1:]...)
		child.Env = env
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		// Leave the old daemon's Job before attaching to a fresh one.
		child.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_BREAKAWAY_FROM_JOB}
		proc, err := launchBackgroundServe(child)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "restart background server: %v\n", err)
			return err
		}
		return proc.releaseProcessTree()
	}
	return daemon.StartDetached(ctx, daemon.StartDetachedOptions{
		Executable: executable,
		Args:       args[1:],
		Env:        env,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
	})
}
