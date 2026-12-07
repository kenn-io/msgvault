//go:build !windows

package cmd

import (
	"context"
	"os"
	"os/exec"
)

// prepareDaemonCLIStop returns how the daemon asks the command it is about to
// start to stop, and a function that frees what the request needs. On Unix
// the request is SIGTERM, which the command handles itself.
func prepareDaemonCLIStop(*exec.Cmd) (request func(*os.Process) error, release func(), err error) {
	return signalDaemonProcess, func() {}, nil
}

// WithDaemonStop returns a context that ends when the daemon that runs this
// command asks it to stop. On Unix that request is SIGTERM, which the caller
// already turns into a cancellation, so the context is returned unchanged.
func WithDaemonStop(ctx context.Context) (context.Context, error) {
	return ctx, nil
}
