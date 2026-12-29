package cmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"sync"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/store"
)

type serveOwnership struct {
	mu            sync.Mutex
	closed        bool
	dataDir       string
	shutdownToken string
	record        daemon.RuntimeRecord
	daemonLock    *cliarchive.DaemonOwnerLock
	lock          *cliarchive.WriteOwnerLock
}

func acquireServeLocks(ctx context.Context, cfg *config.Config) (*serveOwnership, error) {
	if cfg == nil {
		return nil, errors.New("nil config")
	}
	daemonLock, err := cliarchive.TryAcquireDaemonOwnerLock(cfg.Data.DataDir)
	if err != nil {
		return nil, err
	}
	var lock *cliarchive.WriteOwnerLock
	if !store.IsPostgresURL(cfg.DatabaseDSN()) {
		lock, err = cliarchive.AcquireWriteOwnerLock(ctx, cfg.Data.DataDir)
		if err != nil {
			_ = daemonLock.Close()
			return nil, err
		}
	}
	return &serveOwnership{dataDir: cfg.Data.DataDir, daemonLock: daemonLock, lock: lock}, nil
}

func (o *serveOwnership) publishRuntime(cfg *config.Config, host string, port int, version string) error {
	// A rejected contender must not mint a key that changes how clients
	// authenticate to the daemon that already owns this archive.
	if err := cfg.PrepareServerKey(); err != nil {
		return err
	}
	record, token, err := writeDaemonRuntime(o.dataDir, host, port, version, cfg.Server.AuthenticationKey(), effectiveDaemonIdleTimeout(cfg, nil))
	if err != nil {
		return fmt.Errorf("write daemon runtime: %w", err)
	}
	o.record, o.shutdownToken = record, token
	return nil
}

// SetStartupPhase publishes what the starting daemon is currently doing in
// its runtime record so `msgvault daemon status` can report progress while
// the HTTP server is not answering pings yet (for example during a long
// analytics cache rebuild). An empty phase marks startup as finished.
func (o *serveOwnership) SetStartupPhase(phase string) error {
	return o.setRuntimeMetadata(runtimeStartupPhase, phase)
}

func (o *serveOwnership) SetStartupCacheBuildOutcome(outcome daemonanalytics.Outcome) error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil
	}
	if outcome == daemonanalytics.OutcomeFatal {
		if err := writeDurableStartupCacheBuildOutcome(o.dataDir, o.record, outcome); err != nil {
			return err
		}
	}
	return o.setRuntimeMetadataLocked(runtimeStartupCacheBuildOutcome, string(outcome))
}

func (o *serveOwnership) setRuntimeMetadata(key, value string) error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil
	}
	return o.setRuntimeMetadataLocked(key, value)
}

func (o *serveOwnership) setRuntimeMetadataLocked(key, value string) error {
	rec := o.record
	metadata := maps.Clone(rec.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	if value == "" {
		delete(metadata, key)
	} else {
		metadata[key] = value
	}
	rec.Metadata = metadata
	if _, err := daemonRuntimeStore(o.dataDir).Write(rec); err != nil {
		return fmt.Errorf("update daemon runtime metadata %q: %w", key, err)
	}
	o.record = rec
	return nil
}

func (o *serveOwnership) Close() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil
	}
	o.closed = true
	removeDaemonRuntime(o.dataDir)
	return errors.Join(o.lock.Close(), o.daemonLock.Close())
}

// daemonRuntimeHeartbeatInterval is how often serve re-checks that its
// runtime record is still on disk, republishing it when missing.
const daemonRuntimeHeartbeatInterval = 30 * time.Second

// EnsureRuntimeRecord republishes the daemon's runtime record if the file
// has gone missing from disk. A CLI process with a skewed view of process
// identity (a different PID namespace, or jittery boot-time reads in
// older binaries) can wrongly prune the record; republishing lets the
// daemon self-heal instead of staying undiscoverable until it restarts.
func (o *serveOwnership) EnsureRuntimeRecord() error {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil
	}
	store := daemonRuntimeStore(o.dataDir)
	path, err := store.Path(o.record.PID)
	if err != nil {
		return fmt.Errorf("daemon runtime record path: %w", err)
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect daemon runtime record: %w", err)
	}
	if _, err := store.Write(o.record); err != nil {
		return fmt.Errorf("republish daemon runtime record: %w", err)
	}
	return nil
}

// runtimeRecordHeartbeat republishes the runtime record until ctx is
// cancelled. Failures are retried on the next tick rather than surfaced:
// the daemon keeps serving even when the record cannot be rewritten.
// serveOwnership serializes heartbeats with startup-phase updates and
// closure so a tick cannot republish the record after shutdown removes it.
func runtimeRecordHeartbeat(ctx context.Context, ownership *serveOwnership, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = ownership.EnsureRuntimeRecord()
		}
	}
}
