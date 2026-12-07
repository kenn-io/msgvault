package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"go.kenn.io/msgvault/cmd/msgvault/cmd"
)

const exitCodeError = 1

func main() {
	os.Exit(run())
}

func run() int {
	if len(os.Args) == 1 && strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "msgvault-muesli-hook" {
		os.Args = append([]string{os.Args[0], "muesli-hook"}, os.Args[1:]...)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	ctx, err := cmd.WithDaemonStop(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitCodeError
	}

	if err := cmd.ExecuteContext(ctx); err != nil {
		if errors.Is(err, cmd.ErrSyncPaused) {
			return cmd.ExitCodeSyncPaused
		}
		if errors.Is(err, cmd.ErrSyncInterrupted) || isSignalCanceled(ctx, err) {
			return cmd.ExitCodeInterrupted
		}
		return exitCodeError
	}
	return 0
}

func isSignalCanceled(ctx context.Context, err error) bool {
	return errors.Is(err, context.Canceled) && ctx.Err() == context.Canceled
}
