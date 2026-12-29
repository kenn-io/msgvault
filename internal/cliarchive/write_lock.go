package cliarchive

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

const WriteOwnerLockFile = "db.write.lock"

type WriteOwnerLock struct {
	path string
	lock *flock.Flock
}

func WriteOwnerLockPath(dataDir string) string {
	return filepath.Join(dataDir, WriteOwnerLockFile)
}

func AcquireWriteOwnerLock(ctx context.Context, dataDir string) (*WriteOwnerLock, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	default:
	}
	return TryAcquireWriteOwnerLock(dataDir)
}

func TryAcquireWriteOwnerLock(dataDir string) (*WriteOwnerLock, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create data dir for write lock: %w", err)
	}

	path := WriteOwnerLockPath(dataDir)
	lock := flock.New(path)
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("acquire sqlite write-owner lock %s: %w", path, err)
	}
	if !locked {
		return nil, WriteOwnerLockHeldError{path: path}
	}
	return &WriteOwnerLock{path: path, lock: lock}, nil
}

func (l *WriteOwnerLock) Close() error {
	if l == nil || l.lock == nil {
		return nil
	}
	if err := l.lock.Unlock(); err != nil {
		return fmt.Errorf("release sqlite write-owner lock %s: %w", l.path, err)
	}
	return nil
}

type WriteOwnerLockHeldError struct {
	path string
}

func (e WriteOwnerLockHeldError) Error() string {
	return fmt.Sprintf(
		"sqlite archive is already owned by another msgvault process "+
			"(write-owner lock %s is held); stop 'msgvault serve', "+
			"wait for the operation to finish, or retry later",
		e.path,
	)
}
