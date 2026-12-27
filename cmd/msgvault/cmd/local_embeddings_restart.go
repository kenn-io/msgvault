package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/visual"
)

// stopLocalEmbeddingServer is replaced in tests.
var stopLocalEmbeddingServer = stopLocalEmbeddingServerInDir
var inspectLocalEmbeddingInstallation = embedlocal.Inspect

func findLocalEmbeddingServer(ctx context.Context, dir string) (daemon.RuntimeRecord, daemon.PingInfo, bool, error) {
	manager := daemon.Manager{Store: daemon.RuntimeStore{Dir: dir, Prefix: embedlocal.Service}, Discover: daemon.DiscoverOptions{RequirePIDAlive: true, Probe: daemon.ProbeOptions{ExpectedService: embedlocal.Service}}}
	record, info, found, err := manager.Find(ctx)
	if err != nil {
		return record, info, found, fmt.Errorf("find local embedding server: %w", err)
	}
	return record, info, found, nil
}

// localEmbeddingsDirFor returns the directory that serves model. Granite keeps
// its own subdirectory while a protocol 1 server runs in the shared one, and
// after it is installed there, so search on that server and other apps using
// it carry on.
func localEmbeddingsDirFor(ctx context.Context, model string) (string, error) {
	dir, err := localEmbeddingsDir()
	if err != nil || model != embedlocal.Granite30MModel {
		return dir, err
	}
	own := filepath.Join(dir, "granite")
	if _, _, ok, _ := findLocalEmbeddingServer(ctx, own); ok {
		return own, nil
	}
	if status, err := inspectLocalEmbeddingInstallation(ctx, embedlocal.Options{DataDir: own, Model: model, SkipOllama: true}); err == nil && status.DownloadBytes == 0 {
		return own, nil
	}
	if _, info, ok, _ := findLocalEmbeddingServer(ctx, dir); ok && info.Version != embedlocal.Version {
		return own, nil
	}
	return dir, nil
}

const localEmbeddingStopGrace = 10 * time.Second

// localEmbeddingEndpointRestarting resolves the built-in server's endpoint. A
// server started by an older kit lists only Nomic and never exits on its own,
// so it is stopped once and started again.
func localEmbeddingEndpointRestarting(ctx context.Context, opts embedlocal.Options) (string, error) {
	rec, info, ok, err := findLocalEmbeddingServer(ctx, opts.DataDir)
	if err != nil {
		return "", err
	}
	if ok && info.Version == "1" && info.Version != embedlocal.Version {
		if opts.Executable == "" && (opts.Model == "nomic-embed-text" || opts.Model == "nomic-embed-text:latest" || opts.Model == "nomic-embed-text:v1.5") {
			return rec.Endpoint().BaseURL() + "/v1", nil
		}
		if opts.Executable != "" {
			if err := stopLocalEmbeddingServer(ctx, opts.DataDir, rec.PID); err != nil {
				return "", err
			}
		}
	}
	return localEmbeddingEndpoint(ctx, opts)
}

// localVisualEndpoint resolves the built-in server for photo search. A server
// started before models moved out of the system cache cannot read the installed
// ones once that cache is cleared. It answers 424 and is replaced once.
func localVisualEndpoint(ctx context.Context, client *http.Client, opts embedlocal.Options) (string, error) {
	endpoint, err := localEmbeddingEndpointRestarting(ctx, opts)
	if err != nil {
		return "", err
	}
	probe, err := visual.NewKitProvider("kit", endpoint, vector.BuiltinVisualModel, 768, "", client, "")
	if err != nil {
		return "", fmt.Errorf("check local visual model: %w", err)
	}
	// Only 424 calls for a restart; the caller's own request reports the rest.
	_, _, err = probe.EmbedQuery(ctx, visual.QueryInput{Text: "search_query: photo"})
	var providerErr *visual.ProviderError
	if !errors.As(err, &providerErr) || providerErr.StatusCode != http.StatusFailedDependency {
		return endpoint, nil
	}
	rec, _, ok, err := findLocalEmbeddingServer(ctx, opts.DataDir)
	if err != nil {
		return "", err
	}
	if ok {
		if err := stopLocalEmbeddingServer(ctx, opts.DataDir, rec.PID); err != nil {
			return "", err
		}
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
