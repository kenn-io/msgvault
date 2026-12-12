package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
)

// stopLocalEmbeddingServer is replaced in tests.
var stopLocalEmbeddingServer = stopLocalEmbeddingServerInDir

const localEmbeddingStopGrace = 10 * time.Second

// localEmbeddingEndpointRestarting resolves the built-in server's endpoint. A
// server started by an older kit lists only Nomic and never exits on its own,
// so it is stopped once and started again.
func localEmbeddingEndpointRestarting(ctx context.Context, opts embedlocal.Options) (string, error) {
	endpoint, err := localEmbeddingEndpoint(ctx, opts)
	var old *embedlocal.RestartRequiredError
	if !errors.As(err, &old) {
		return endpoint, err
	}
	if err := stopLocalEmbeddingServer(ctx, opts.DataDir, old.PID); err != nil {
		return "", err
	}
	return localEmbeddingEndpoint(ctx, opts)
}

func stopLocalEmbeddingServerInDir(ctx context.Context, dir string, pid int) error {
	store := daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}
	release, err := store.AcquireStartLock(ctx)
	if err != nil {
		return fmt.Errorf("lock embeddings server startup: %w", err)
	}
	defer release()
	manager := daemon.Manager{Store: store, Discover: daemon.DiscoverOptions{RequirePIDAlive: true, Probe: daemon.ProbeOptions{ExpectedService: embedlocal.Service}}}
	rec, _, ok, err := manager.Find(ctx)
	if err != nil {
		return fmt.Errorf("find embeddings server: %w", err)
	}
	if !ok || rec.PID != pid {
		return errors.New("embeddings server changed; try again")
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find embeddings server process: %w", err)
	}
	if err := signalDaemonProcess(process); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("stop embeddings server: %w", err)
	}
	deadline := time.Now().Add(localEmbeddingStopGrace)
	for daemon.ProcessAlive(pid) {
		if time.Now().After(deadline) {
			if err := killDaemonProcess(process); err != nil && !errors.Is(err, os.ErrProcessDone) {
				return fmt.Errorf("kill embeddings server: %w", err)
			}
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return nil
}
