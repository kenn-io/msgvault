// Package cliarchive coordinates daemon and SQLite writer ownership of local archives.
package cliarchive

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

const DaemonOwnerLockFile = "daemon.lock"

type DaemonOwnerLock struct {
	path string
	lock *flock.Flock
}

func DaemonOwnerLockPath(dataDir string) string {
	return filepath.Join(dataDir, DaemonOwnerLockFile)
}

// DaemonOwnerLockHeld reports whether another process currently owns the
// archive's daemon lease. A missing lock is cleanly unheld; other filesystem
// errors are returned so safety-critical callers can fail closed. The lease
// can establish that daemon startup is in progress even when process
// create-time reads are temporarily inconsistent; it does not authenticate a
// runtime record's PID or HTTP endpoint.
func DaemonOwnerLockHeld(dataDir string) (bool, error) {
	path := DaemonOwnerLockPath(dataDir)
	lock := flock.New(path, flock.SetFlag(os.O_RDWR))
	locked, err := lock.TryLock()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("probe daemon lock %s: %w", path, err)
	}
	if err := lock.Close(); err != nil {
		return false, fmt.Errorf("close daemon lock probe %s: %w", path, err)
	}
	return !locked, nil
}

func TryAcquireDaemonOwnerLock(dataDir string) (*DaemonOwnerLock, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir for daemon lock: %w", err)
	}
	path := DaemonOwnerLockPath(dataDir)
	lock := flock.New(path)
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("acquire daemon lock %s: %w", path, err)
	}
	if !locked {
		return nil, DaemonOwnerLockHeldError{Path: path}
	}
	return &DaemonOwnerLock{path: path, lock: lock}, nil
}

func (l *DaemonOwnerLock) Close() error {
	if l == nil || l.lock == nil {
		return nil
	}
	if err := l.lock.Unlock(); err != nil {
		return fmt.Errorf("release daemon lock %s: %w", l.path, err)
	}
	return nil
}

type DaemonOwnerLockHeldError struct {
	Path string
	URL  string
}

func (e DaemonOwnerLockHeldError) Error() string {
	if e.URL != "" {
		return fmt.Sprintf("msgvault running at %s; open this URL in your browser; to run in the foreground, run msgvault daemon stop first", e.URL)
	}
	return fmt.Sprintf(
		"msgvault daemon is already running for this data directory "+
			"(daemon lock %s is held); stop it with `msgvault daemon stop` "+
			"or use `msgvault daemon status` to inspect it",
		e.Path,
	)
}
