package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"go.kenn.io/msgvault/cmd/msgvault/cmd"
)

func main() {
	os.Exit(run())
}

func interruptContext() (context.Context, context.CancelFunc) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	// Restore default signal handling while the first interrupt drains.
	context.AfterFunc(ctx, cancel)
	return ctx, cancel
}

func run() int {
	os.Args = cmd.LauncherArgs(os.Args)
	ctx, cancel := interruptContext()
	defer cancel()

	if err := cmd.ExecuteContext(ctx); err != nil {
		if errors.Is(err, cmd.ErrSyncInterrupted) || isSignalCanceled(ctx, err) {
			return cmd.ExitCodeInterrupted
		}
		return cmd.ExitCode(err)
	}
	return 0
}

func isSignalCanceled(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) && ctx.Err() == context.Canceled
}
